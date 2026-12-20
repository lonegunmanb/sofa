package domain

import "strings"

// OutcomeAbandonedPreExec is the outcome assigned to reclaimed orphan slots.
const OutcomeAbandonedPreExec = "ABANDONED_PRE_EXEC"

const handoffCheckpointReadyReason = "HANDOFF_DRAINING: handoff checkpoint is already saved; stop calling tools and finish the current response immediately to switch to a new context."

// CanReclaimOrphan checks the exact four orphan-reclamation conditions:
// Approved && ExpectsStreamStart && !StreamStarted && ApprovedStep < ModelStepSeq.
func CanReclaimOrphan(slot InFlightSlot, modelStepSeq int64) bool {
	if slot.Completed {
		return false
	}
	return slot.Approved &&
		slot.ExpectsStreamStart &&
		!slot.StreamStarted &&
		slot.ApprovedStep < modelStepSeq
}

// ReclaimOrphansAfterFlushAck reclaims only exact four-condition orphans once a
// host barrier FlushAck has been observed.
func ReclaimOrphansAfterFlushAck(slots []InFlightSlot, flushAck bool, modelStepSeq int64) OrphanReclaimResult {
	result := OrphanReclaimResult{Slots: make([]InFlightSlot, 0, len(slots))}
	for _, slot := range slots {
		cloned := cloneSlot(slot)
		if flushAck && CanReclaimOrphan(cloned, modelStepSeq) {
			rollback := cloned.ReadOnlyReservationHeld
			cloned.Outcome = OutcomeAbandonedPreExec
			cloned.ReadOnlyReservationHeld = false
			result.Reclaimed = append(result.Reclaimed, ReclaimedSlot{
				Slot:                  cloneSlot(cloned),
				Reason:                OutcomeAbandonedPreExec,
				RollbackReadOnlyQuota: rollback,
			})
			continue
		}
		result.Slots = append(result.Slots, cloned)
	}
	return result
}

// ApplyReadOnlyQuotaRollback marks a held pre-deducted reservation for rollback
// whenever the final decision is a denial.
func ApplyReadOnlyQuotaRollback(decision ReadOnlyDecision, reservationHeld bool) ReadOnlyDecision {
	if !decision.Allowed && reservationHeld {
		decision.RollbackReadOnlyQuota = true
	}
	return decision
}

// AppendPendingAdvisory appends an advisory once, preserving existing content
// and ignoring duplicates. It is pure and returns a new string.
func AppendPendingAdvisory(pending, advisory string) string {
	cleanedPending := strings.TrimSpace(pending)
	cleanedAdvisory := strings.TrimSpace(advisory)
	if cleanedAdvisory == "" {
		return cleanedPending
	}
	if cleanedPending == "" {
		return cleanedAdvisory
	}
	if advisoryBlockPresent(cleanedPending, cleanedAdvisory) || strings.Contains(cleanedPending, cleanedAdvisory) {
		return cleanedPending
	}
	return cleanedPending + "\n\n" + cleanedAdvisory
}

// AppendAdvisoryContext is an alias for AppendPendingAdvisory.
func AppendAdvisoryContext(pending, advisory string) string {
	return AppendPendingAdvisory(pending, advisory)
}

func advisoryBlocks(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	raw := strings.Split(text, "\n\n")
	blocks := make([]string, 0, len(raw))
	for _, block := range raw {
		trimmed := strings.TrimSpace(block)
		if trimmed != "" {
			blocks = append(blocks, trimmed)
		}
	}
	return blocks
}

func advisoryBlockPresent(existing, target string) bool {
	for _, block := range advisoryBlocks(existing) {
		if block == target {
			return true
		}
	}
	return false
}

// RemoveAdvisoryPart removes one advisory block from pending context.
func RemoveAdvisoryPart(existing, target string) string {
	cleanedExisting := strings.TrimSpace(existing)
	cleanedTarget := strings.TrimSpace(target)
	if cleanedExisting == "" || cleanedTarget == "" {
		return cleanedExisting
	}
	if strings.Contains(cleanedTarget, "\n\n") && strings.Contains(cleanedExisting, cleanedTarget) {
		trimmed := strings.TrimSpace(strings.Replace(cleanedExisting, cleanedTarget, "", 1))
		for strings.Contains(trimmed, "\n\n\n") {
			trimmed = strings.ReplaceAll(trimmed, "\n\n\n", "\n\n")
		}
		return trimmed
	}
	blocks := advisoryBlocks(cleanedExisting)
	kept := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block == cleanedTarget {
			continue
		}
		if strings.Contains(block, cleanedTarget) {
			block = strings.TrimSpace(strings.Replace(block, cleanedTarget, "", 1))
			for strings.Contains(block, "\n\n") {
				block = strings.ReplaceAll(block, "\n\n", "\n")
			}
		}
		if block != "" {
			kept = append(kept, block)
		}
	}
	return strings.Join(kept, "\n\n")
}

// RemovePendingAdvisory is an alias for RemoveAdvisoryPart.
func RemovePendingAdvisory(pending, advisory string) string {
	return RemoveAdvisoryPart(pending, advisory)
}

// ConsumePendingAdvisory performs a single consumption: the full pending text
// is delivered and the remaining value is empty. A second call sees nothing.
func ConsumePendingAdvisory(pending string) (delivered, remaining string) {
	trimmed := strings.TrimSpace(pending)
	if trimmed == "" {
		return "", ""
	}
	return trimmed, ""
}

// DeliverPendingAdvisory returns pending advisories to be delivered. When the
// plugin does not support post-tool context, nothing is consumed and the
// advisories are preserved for the next available boundary.
func DeliverPendingAdvisory(pending string, supportsPostToolContext bool) AdvisoryDelivery {
	blocks := advisoryBlocks(pending)
	if len(blocks) == 0 {
		return AdvisoryDelivery{}
	}
	if !supportsPostToolContext {
		return AdvisoryDelivery{Remaining: blocks, Preserved: true}
	}
	return AdvisoryDelivery{Delivered: blocks}
}

// DeliverAdvisories is the value-slice equivalent of DeliverPendingAdvisory.
func DeliverAdvisories(pending []string, supportsPostToolContext bool) AdvisoryDelivery {
	cleaned := make([]string, 0, len(pending))
	for _, advisory := range pending {
		if trimmed := strings.TrimSpace(advisory); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return AdvisoryDelivery{}
	}
	if !supportsPostToolContext {
		return AdvisoryDelivery{Remaining: cleaned, Preserved: true}
	}
	return AdvisoryDelivery{Delivered: cleaned}
}

// HandoffDenialReason returns the generic handoff denial guidance. The caller
// injects its checkpoint tool name, so this package contains no hardcoded
// deployment-specific tool identifiers. The post-checkpoint state instructs
// the agent to stop calling tools rather than requesting another checkpoint.
func HandoffDenialReason(state HandoffState, checkpointToolName string) string {
	tool := strings.TrimSpace(checkpointToolName)
	if tool == "" {
		tool = "the checkpoint tool"
	}
	switch state {
	case HandoffDrainingReadOnly:
		return "HANDOFF_DRAINING: read-only exploration is locked at the 80% context watermark; " +
			"save pending edits and call " + tool +
			" now with exact file:line:function coordinates, verified hypotheses, and the next edit."
	case HandoffDrainingGraceExhausted:
		return "HANDOFF_DRAINING: the non-read tool grace window is exhausted; call " + tool +
			" now with exact file:line:function coordinates, verified hypotheses, and the next edit."
	case HandoffCheckpointReady:
		return handoffCheckpointReadyReason
	default:
		return ""
	}
}

// PostCheckpointHandoffGuidance is the fixed guidance used after a handoff
// checkpoint has already been saved.
func PostCheckpointHandoffGuidance() string {
	return handoffCheckpointReadyReason
}

// EvaluateMetaDraft applies the bounded META draft exemption: within the
// configured quota a META draft is exempt from the read-only bucket, and once
// the quota is exhausted it is denied without charging the regular bucket.
func EvaluateMetaDraft(category Category, used, limit int) MetaDraftDecision {
	if normalizeCategory(category) != CategoryMeta {
		return MetaDraftDecision{Allowed: true}
	}
	if used < 0 {
		used = 0
	}
	if limit <= 0 {
		return MetaDraftDecision{Allowed: true, Exempt: true}
	}
	remaining := limit - used
	if remaining <= 0 {
		return MetaDraftDecision{Allowed: false, Exempt: true, Exhausted: true}
	}
	return MetaDraftDecision{
		Allowed:          true,
		Exempt:           true,
		RemainingCredits: remaining,
	}
}
