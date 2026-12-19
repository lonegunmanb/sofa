package domain

import "strings"

func normalizeCategory(category Category) Category {
	switch strings.ToUpper(strings.TrimSpace(string(category))) {
	case string(CategoryMeta):
		return CategoryMeta
	case string(CategoryRead):
		return CategoryRead
	case string(CategoryExec):
		return CategoryExec
	case string(CategoryWrite):
		return CategoryWrite
	default:
		return CategoryUnspecified
	}
}

func categoryRank(category Category) int {
	switch normalizeCategory(category) {
	case CategoryMeta:
		return 1
	case CategoryRead:
		return 2
	case CategoryExec:
		return 4
	case CategoryWrite:
		return 5
	default:
		return 3
	}
}

// MergeCategory combines observed categories using the strict precedence
// WRITE > EXEC > UNSPECIFIED > READ > META. Unknown values are treated as
// UNSPECIFIED so they can never downgrade a classification to READ or META.
func MergeCategory(categories ...Category) Category {
	best := CategoryUnspecified
	bestRank := 0
	seen := false
	for _, category := range categories {
		if strings.TrimSpace(string(category)) == "" {
			continue
		}
		seen = true
		normalized := normalizeCategory(category)
		rank := categoryRank(normalized)
		if rank > bestRank {
			best = normalized
			bestRank = rank
		}
	}
	if !seen || bestRank == 0 {
		return CategoryUnspecified
	}
	return best
}

// EffectiveCategory is an explicit alias for MergeCategory.
func EffectiveCategory(categories ...Category) Category {
	return MergeCategory(categories...)
}

func normalizeManifest(manifest ToolManifest) ToolManifest {
	return ToolManifest{
		Builtins:             cloneBuiltinSpecs(manifest.Builtins),
		HostTools:            cloneHostSpecs(manifest.HostTools),
		MCPReadOnlyWhitelist: cloneStrings(manifest.MCPReadOnlyWhitelist),
	}
}

func findBuiltin(manifest ToolManifest, name string) (BuiltinToolSpec, bool) {
	for _, spec := range manifest.Builtins {
		if strings.EqualFold(strings.TrimSpace(spec.Name), name) {
			return spec, true
		}
	}
	return BuiltinToolSpec{}, false
}

func findHostTool(manifest ToolManifest, name string) (HostToolSpec, bool) {
	for _, spec := range manifest.HostTools {
		if strings.EqualFold(strings.TrimSpace(spec.Name), name) {
			return spec, true
		}
	}
	return HostToolSpec{}, false
}

func isMCPToolName(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "mcp__")
}

func mcpWhitelisted(manifest ToolManifest, name string) bool {
	for _, allowed := range manifest.MCPReadOnlyWhitelist {
		if strings.EqualFold(strings.TrimSpace(allowed), name) {
			return true
		}
	}
	return false
}

func builtinToolSpec(spec BuiltinToolSpec) ToolSpec {
	category := normalizeCategory(spec.Category)
	return ToolSpec{
		Name:               spec.Name,
		Category:           category,
		PathArgKeys:        cloneStrings(spec.PathArgKeys),
		ExpectsStreamStart: spec.ExpectsStreamStart,
		Registered:         category != CategoryUnspecified,
	}
}

func hostToolSpec(spec HostToolSpec) ToolSpec {
	category := normalizeCategory(spec.Category)
	return ToolSpec{
		Name:                 spec.Name,
		Category:             category,
		PathArgKeys:          cloneStrings(spec.PathArgKeys),
		ExpectsStreamStart:   spec.ExpectsStreamStart,
		Registered:           category != CategoryUnspecified,
		IsHost:               true,
		RequiresNonHostDrain: spec.RequiresNonHostDrain,
	}
}

func lookupMCPTool(manifest ToolManifest, name string) ToolSpec {
	allowed := mcpWhitelisted(manifest, name)
	var resolved ToolSpec
	registered := false
	if spec, ok := findBuiltin(manifest, name); ok {
		resolved = builtinToolSpec(spec)
		registered = true
	} else if spec, ok := findHostTool(manifest, name); ok {
		resolved = hostToolSpec(spec)
		registered = true
	}
	if !registered {
		if !allowed {
			return ToolSpec{
				Name:       name,
				Category:   CategoryUnspecified,
				IsMCP:      true,
				AllowedMCP: false,
			}
		}
		return ToolSpec{
			Name:       name,
			Category:   CategoryRead,
			Registered: true,
			IsMCP:      true,
			AllowedMCP: true,
		}
	}
	resolved.IsMCP = true
	resolved.AllowedMCP = allowed
	return resolved
}

// LookupTool resolves a tool name against builtins, host tools, then the MCP
// read-only whitelist. Every mcp__ name is gated on explicit whitelist
// membership for read-only authorization even when it is also registered in the
// manifest; registered capability metadata is preserved while AllowedMCP stays
// false.
func LookupTool(manifest ToolManifest, name string) ToolSpec {
	trimmed := strings.TrimSpace(name)
	if isMCPToolName(trimmed) {
		return lookupMCPTool(manifest, trimmed)
	}
	if spec, ok := findBuiltin(manifest, trimmed); ok {
		return builtinToolSpec(spec)
	}
	if spec, ok := findHostTool(manifest, trimmed); ok {
		return hostToolSpec(spec)
	}
	return ToolSpec{Name: trimmed, Category: CategoryUnspecified}
}

// ParseReadOnlyExecMode normalizes a configured mode, defaulting fail-closed
// to ReadOnlyExecDeny for empty or unknown values.
func ParseReadOnlyExecMode(mode ReadOnlyExecMode) ReadOnlyExecMode {
	switch strings.ToLower(strings.TrimSpace(string(mode))) {
	case string(ReadOnlyExecAllow), "read_only_exec_allow":
		return ReadOnlyExecAllow
	case string(ReadOnlyExecPureReadOnly), "read_only_exec_pure_read_only":
		return ReadOnlyExecPureReadOnly
	case string(ReadOnlyExecDeny), "read_only_exec_deny":
		return ReadOnlyExecDeny
	default:
		return ReadOnlyExecDeny
	}
}

func normalizedExecMode(mode ReadOnlyExecMode) ReadOnlyExecMode {
	return ParseReadOnlyExecMode(mode)
}

// HostToolBarrierPolicyForSpec derives the generic barrier policy solely from
// the manifest flag, with zero tool-name special cases.
func HostToolBarrierPolicyForSpec(spec HostToolSpec) HostToolBarrierPolicy {
	if spec.RequiresNonHostDrain {
		return BarrierDrainNonHost
	}
	return BarrierNone
}

// HostToolBarrierPolicyFor resolves a tool name and returns its barrier policy.
func HostToolBarrierPolicyFor(manifest ToolManifest, toolName string) HostToolBarrierPolicy {
	spec, ok := findHostTool(manifest, strings.TrimSpace(toolName))
	if !ok {
		return BarrierNone
	}
	return HostToolBarrierPolicyForSpec(spec)
}

// ShouldChargeParentReadOnlyBucket reports whether a tool occurrence consumes
// the parent session read-only bucket. Subagent READ/META calls are exempt.
func ShouldChargeParentReadOnlyBucket(subagentID string, category Category) bool {
	normalized := normalizeCategory(category)
	if strings.TrimSpace(subagentID) != "" &&
		(normalized == CategoryRead || normalized == CategoryMeta) {
		return false
	}
	return true
}

func denyDecision(category Category, code, reason string, reservationHeld bool) ReadOnlyDecision {
	return ReadOnlyDecision{
		Allowed:               false,
		Code:                  code,
		Reason:                reason,
		EffectiveCategory:     category,
		RollbackReadOnlyQuota: reservationHeld,
	}
}

func classifyReadOnlyTool(spec ToolSpec, req ReadOnlyRequest) (ReadOnlyDecision, bool) {
	effective := MergeCategory(spec.Category, req.Category, req.EscalationCategory)
	if effective == CategoryWrite {
		return denyDecision(effective, "READ_ONLY_WRITE_DENIED",
			"write tools are denied in read-only mode", req.ReadOnlyReservationHeld), true
	}
	if spec.IsMCP && !spec.AllowedMCP {
		return denyDecision(effective, "READ_ONLY_MCP_DENIED",
			"non-whitelisted MCP tools are denied in read-only mode",
			req.ReadOnlyReservationHeld), true
	}
	if !spec.Registered {
		return denyDecision(effective, "READ_ONLY_UNREGISTERED_DENIED",
			"unregistered tools are denied in read-only mode",
			req.ReadOnlyReservationHeld), true
	}
	if effective == CategoryUnspecified {
		return denyDecision(effective, "READ_ONLY_UNSPECIFIED_DENIED",
			"unspecified tools are denied in read-only mode",
			req.ReadOnlyReservationHeld), true
	}
	return ReadOnlyDecision{EffectiveCategory: effective}, false
}

func pauseDenied(effective Category, req ReadOnlyRequest) bool {
	if !req.PauseRequested && !req.Paused {
		return false
	}
	return effective != CategoryRead && effective != CategoryMeta
}

func evaluateMetaReadOnly(effective Category, req ReadOnlyRequest) ReadOnlyDecision {
	meta := EvaluateMetaDraft(effective, req.MetaDraftUsed, req.MetaDraftLimit)
	if !meta.Allowed {
		return denyDecision(effective, "META_DRAFT_BOUND_EXHAUSTED",
			"bounded meta draft exemption is exhausted", req.ReadOnlyReservationHeld)
	}
	return ReadOnlyDecision{
		Allowed:                    true,
		Code:                       "META_DRAFT_ALLOWED",
		EffectiveCategory:          effective,
		ChargeParentReadOnlyBucket: false,
		MetaExempt:                 true,
	}
}

func evaluateExecReadOnly(effective Category, req ReadOnlyRequest) ReadOnlyDecision {
	mode := normalizedExecMode(req.ReadOnlyExecMode)
	if mode != ReadOnlyExecAllow {
		return denyDecision(effective, "READ_ONLY_EXEC_DENIED",
			"exec tools are denied in the configured read-only exec mode",
			req.ReadOnlyReservationHeld)
	}
	return ReadOnlyDecision{
		Allowed:                    true,
		Code:                       "READ_ONLY_EXEC_ALLOWED",
		EffectiveCategory:          effective,
		ChargeParentReadOnlyBucket: ShouldChargeParentReadOnlyBucket(req.SubagentID, effective),
	}
}

// EvaluateReadOnlyPolicy is the graded read-only and pause policy. It merges
// observed and escalating categories strictly, hard-denies WRITE and
// unknown/non-whitelisted tools, applies ReadOnlyExecMode to EXEC, and rolls
// back any held read-only reservation on denial.
func EvaluateReadOnlyPolicy(manifest ToolManifest, req ReadOnlyRequest) ReadOnlyDecision {
	cleanManifest := normalizeManifest(manifest)
	spec := LookupTool(cleanManifest, req.ToolName)
	if decision, denied := classifyReadOnlyTool(spec, req); denied {
		return decision
	}
	effective := MergeCategory(spec.Category, req.Category, req.EscalationCategory)
	if pauseDenied(effective, req) {
		return denyDecision(effective, "PAUSE_DENIED",
			"tool denied while pausing or paused", req.ReadOnlyReservationHeld)
	}
	if effective == CategoryMeta {
		return evaluateMetaReadOnly(effective, req)
	}
	if effective == CategoryExec {
		return evaluateExecReadOnly(effective, req)
	}
	return ReadOnlyDecision{
		Allowed:                    true,
		Code:                       "READ_ONLY_READ_ALLOWED",
		EffectiveCategory:          effective,
		ChargeParentReadOnlyBucket: ShouldChargeParentReadOnlyBucket(req.SubagentID, effective),
	}
}

// EvaluateReadOnlyEscalation evaluates a dual-channel category escalation.
func EvaluateReadOnlyEscalation(manifest ToolManifest, req ReadOnlyRequest, escalated Category) ReadOnlyDecision {
	req.EscalationCategory = MergeCategory(req.EscalationCategory, escalated)
	return EvaluateReadOnlyPolicy(manifest, req)
}

// CheckPauseGate applies the generic pause gate to a tool category.
func CheckPauseGate(category Category, pauseRequested, paused bool) (bool, string) {
	normalized := normalizeCategory(category)
	if !pauseRequested && !paused {
		return true, ""
	}
	if normalized == CategoryRead || normalized == CategoryMeta {
		return true, ""
	}
	return false, "PAUSE_DENIED"
}
