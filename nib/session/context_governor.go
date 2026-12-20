package session

import (
	"strings"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	// DefaultHandoffWatermarkRatio is the context fill ratio that enters HANDOFF_DRAINING.
	DefaultHandoffWatermarkRatio = 0.80
	// DefaultHandoffGraceToolCalls bounds the non-read tool calls allowed while draining.
	DefaultHandoffGraceToolCalls = 5
	// DefaultMaxHandoffRotations caps active watermark rotations per Work attempt.
	DefaultMaxHandoffRotations = 4
	// DefaultMaxQCHandoffRotations caps active watermark rotations per QC round so a
	// misbehaving QC session cannot spin through fresh sessions forever.
	DefaultMaxQCHandoffRotations = 2

	minTokenDropBaselineFloor       = 32000
	minTokenDropLimitFraction       = 0.35
	tokenDropRatioThreshold         = 0.50
	blindDenyPreemptStrikeThreshold = 2
)

const handoffDrainingAdvisory = "[HARNESS HANDOFF 80%] Context window reached 80% of auto-compaction threshold. Read-only exploration is now locked. Within 5 tool calls, save any pending edits and call sofa_checkpoint with exact (1) file:line:function coordinates, (2) verified/ruled-out hypotheses & latest test result, and (3) exact next edit command. A fresh 0%-load session will immediately continue from your checkpoint."

const qcHandoffDrainingAdvisory = "[QC HANDOFF 80%] QC context window reached 80% of auto-compaction threshold. Within 5 tool calls, call sofa_qc_handoff with audited_files, verified_findings, open_issue_ids, overlay_test_design, overlay_test_status, and remaining_checks. Do not submit a verdict unless the audit is complete. A fresh 0%-load QC session will immediately continue in the same QC round from your handoff summary and the retained QC ledger."

type blindDenyReason struct {
	key    string
	reason string
}

// ContextGovernor is the pure generation-fenced state machine for active watermark handoff,
// passive compaction reinjection deduplication, and blind-deny preemption. Callers must hold the
// owning GateController mutex when invoking its methods.
type ContextGovernor struct {
	generation             uint64
	handoffDraining        bool
	handoffGraceRemaining  int
	handoffRotations       int
	maxHandoffRotations    int
	handoffCheckpointReady bool
	forcedLedgerHandoff    bool
	nativePressure         bool
	lastPressure           runtime.ContextPressure
	highWaterTokens        int64
	reinjectedAtSample     uint64
	reinjectedRecorded     bool
	sampleSeq              uint64
	turnBlindDenies        int
	blindPreemptRequested  bool
	pendingBlindDenyReason []blindDenyReason
	exemptReadOnly         bool
}

// NewContextGovernor creates a governor at session generation 1.
func NewContextGovernor() *ContextGovernor {
	return &ContextGovernor{generation: 1, maxHandoffRotations: DefaultMaxHandoffRotations}
}

// SetMaxHandoffRotations overrides the per-attempt active handoff rotation cap.
// Values <= 0 restore the package default.
func (g *ContextGovernor) SetMaxHandoffRotations(limit int) {
	if limit <= 0 {
		g.maxHandoffRotations = DefaultMaxHandoffRotations
		return
	}
	g.maxHandoffRotations = limit
}

// MaxHandoffRotations reports the configured active handoff rotation cap.
func (g *ContextGovernor) MaxHandoffRotations() int {
	if g.maxHandoffRotations <= 0 {
		return DefaultMaxHandoffRotations
	}
	return g.maxHandoffRotations
}

// Generation reports the current session generation.
func (g *ContextGovernor) Generation() uint64 {
	return g.generation
}

// HandoffDraining reports whether the active 80% watermark handoff is in progress.
func (g *ContextGovernor) HandoffDraining() bool {
	return g.handoffDraining
}

// SetHandoffDraining synchronizes the draining flag with the owning GateController.
func (g *ContextGovernor) SetHandoffDraining(draining bool) {
	g.handoffDraining = draining
}

// HandoffRotations reports how many active handoff checkpoints have been persisted.
func (g *ContextGovernor) HandoffRotations() int {
	return g.handoffRotations
}

// HandoffCheckpointReady reports whether the draining cycle has persisted its handoff checkpoint.
func (g *ContextGovernor) HandoffCheckpointReady() bool {
	return g.handoffCheckpointReady
}

// HandoffGraceRemaining reports how many non-read tool calls remain in the draining grace window.
func (g *ContextGovernor) HandoffGraceRemaining() int {
	return g.handoffGraceRemaining
}

// ForcedLedgerHandoff reports whether the five-call grace expired without a checkpoint.
func (g *ContextGovernor) ForcedLedgerHandoff() bool {
	return g.forcedLedgerHandoff
}

// SetExemptReadOnly marks the owning session as a read-only role exempt from active handoff.
func (g *ContextGovernor) SetExemptReadOnly(exempt bool) {
	g.exemptReadOnly = exempt
}

// AdvanceGeneration increments the generation and clears per-session pressure and strike state.
// Handoff rotation accounting intentionally persists across rotations for the Work attempt cap.
func (g *ContextGovernor) AdvanceGeneration() {
	g.generation++
	g.handoffDraining = false
	g.handoffGraceRemaining = 0
	g.handoffCheckpointReady = false
	g.forcedLedgerHandoff = false
	g.nativePressure = false
	g.lastPressure = runtime.ContextPressure{}
	g.highWaterTokens = 0
	g.reinjectedAtSample = 0
	g.reinjectedRecorded = false
	g.sampleSeq = 0
	g.turnBlindDenies = 0
	g.blindPreemptRequested = false
	g.pendingBlindDenyReason = nil
}

// ObserveContextPressure applies one main-session context sample. It returns whether draining was
// entered and whether a silent compaction was inferred from a >50% token drop.
func (g *ContextGovernor) ObserveContextPressure(gen uint64, p runtime.ContextPressure) (bool, bool) {
	if gen != g.generation || g.exemptReadOnly {
		return false, false
	}
	g.nativePressure = true
	g.sampleSeq++
	g.lastPressure = p
	floor := g.tokenDropFloor(p.Known, p.EffectiveAutoCompactLimit)
	if g.observeSample(p.CurrentContextTokens, floor) {
		g.reinjectedAtSample = g.sampleSeq
		g.reinjectedRecorded = true
		return false, true
	}
	if g.shouldEnterDraining(p) {
		g.handoffDraining = true
		g.handoffGraceRemaining = DefaultHandoffGraceToolCalls
		return true, false
	}
	return false, false
}

// ObserveRawInputTokens applies the L1 black-box fallback using raw input tokens from
// EventAssistantUsage.
func (g *ContextGovernor) ObserveRawInputTokens(gen uint64, curr int64) bool {
	if gen != g.generation || curr <= 0 || g.nativePressure {
		return false
	}
	g.sampleSeq++
	floor := g.tokenDropFloor(g.lastPressure.Known, g.lastPressure.EffectiveAutoCompactLimit)
	if g.observeSample(curr, floor) {
		g.reinjectedAtSample = g.sampleSeq
		g.reinjectedRecorded = true
		return true
	}
	return false
}

// ObserveCompactionCompleted applies an explicit compaction event and returns true only when this
// sample step has not already triggered a silent-compaction reinjection.
func (g *ContextGovernor) ObserveCompactionCompleted(gen uint64) bool {
	if gen != g.generation {
		return false
	}
	g.handoffDraining = false
	g.handoffGraceRemaining = 0
	g.handoffCheckpointReady = false
	g.forcedLedgerHandoff = false
	if g.reinjectedRecorded && g.reinjectedAtSample == g.sampleSeq {
		g.highWaterTokens = 0
		return false
	}
	g.highWaterTokens = 0
	g.reinjectedAtSample = g.sampleSeq
	g.reinjectedRecorded = true
	return true
}

// MarkHandoffCheckpointReady records a persisted checkpoint while draining.
func (g *ContextGovernor) MarkHandoffCheckpointReady() bool {
	if !g.handoffDraining || g.handoffCheckpointReady {
		return false
	}
	g.handoffRotations++
	g.handoffCheckpointReady = true
	g.forcedLedgerHandoff = false
	return true
}

// ConsumeHandoffGrace spends one non-read tool call from the draining grace window.
func (g *ContextGovernor) ConsumeHandoffGrace() bool {
	if g.handoffGraceRemaining <= 0 {
		return false
	}
	g.handoffGraceRemaining--
	return true
}

// MaybeForceLedgerHandoff returns true once when the five-call grace has been consumed without a
// checkpoint, arming a forced ledger-based handoff.
func (g *ContextGovernor) MaybeForceLedgerHandoff() bool {
	if !g.handoffDraining || g.handoffCheckpointReady || g.forcedLedgerHandoff || g.handoffGraceRemaining > 0 {
		return false
	}
	g.forcedLedgerHandoff = true
	g.handoffRotations++
	return true
}

// ResetHandoffCycle clears the per-cycle flags after a fresh session has received its handoff
// prompt. Rotation counts are retained for the attempt cap.
func (g *ContextGovernor) ResetHandoffCycle() {
	g.handoffCheckpointReady = false
	g.forcedLedgerHandoff = false
}

// ResetTurnBlindDenies clears the per-turn blind-deny strike counter.
func (g *ContextGovernor) ResetTurnBlindDenies() {
	g.turnBlindDenies = 0
	g.blindPreemptRequested = false
}

// RecordBlindDeny deduplicates one blind PreToolUse denial by gate category and advances the
// per-turn strike count.
func (g *ContextGovernor) RecordBlindDeny(key, reason string) {
	key = strings.TrimSpace(key)
	reason = strings.TrimSpace(reason)
	if key != "" && reason != "" {
		found := false
		for i := range g.pendingBlindDenyReason {
			if g.pendingBlindDenyReason[i].key == key {
				g.pendingBlindDenyReason[i].reason = reason
				found = true
				break
			}
		}
		if !found {
			g.pendingBlindDenyReason = append(g.pendingBlindDenyReason, blindDenyReason{key: key, reason: reason})
		}
	}
	g.turnBlindDenies++
}

// ShouldPreemptBlind reports whether the current blind-deny strike count requires aborting the turn
// to deliver the deduplicated reasons in the next-turn prompt.
func (g *ContextGovernor) ShouldPreemptBlind(tokensZero bool) bool {
	if g.blindPreemptRequested || len(g.pendingBlindDenyReason) == 0 {
		return false
	}
	should := (g.handoffDraining && g.turnBlindDenies >= 1) ||
		(tokensZero && g.turnBlindDenies >= blindDenyPreemptStrikeThreshold)
	if should {
		g.blindPreemptRequested = true
	}
	return should
}

// PendingBlindDenyFeedback reports whether this turn requested a blind preemption and still has
// deduplicated reasons to deliver in the next prompt.
func (g *ContextGovernor) PendingBlindDenyFeedback() bool {
	return g.blindPreemptRequested && len(g.pendingBlindDenyReason) > 0
}

// DrainBlindDenyReasons returns the ordered deduplicated blind-deny reasons and clears them.
func (g *ContextGovernor) DrainBlindDenyReasons() []string {
	if len(g.pendingBlindDenyReason) == 0 {
		return nil
	}
	reasons := make([]string, 0, len(g.pendingBlindDenyReason))
	for _, entry := range g.pendingBlindDenyReason {
		if entry.reason != "" {
			reasons = append(reasons, entry.reason)
		}
	}
	g.pendingBlindDenyReason = nil
	return reasons
}

func (g *ContextGovernor) shouldEnterDraining(p runtime.ContextPressure) bool {
	return p.Known &&
		p.EffectiveAutoCompactLimit > 0 &&
		p.FillRatio >= DefaultHandoffWatermarkRatio &&
		!g.handoffDraining &&
		g.handoffRotations < g.MaxHandoffRotations()
}

func (g *ContextGovernor) tokenDropFloor(known bool, limit int64) int64 {
	floor := int64(minTokenDropBaselineFloor)
	if known && int64(float64(limit)*minTokenDropLimitFraction) > floor {
		floor = int64(float64(limit) * minTokenDropLimitFraction)
	}
	return floor
}

func (g *ContextGovernor) observeSample(curr, floor int64) bool {
	if g.highWaterTokens >= floor && curr > 0 && float64(curr) < float64(g.highWaterTokens)*tokenDropRatioThreshold {
		g.highWaterTokens = curr
		g.handoffDraining = false
		g.handoffGraceRemaining = 0
		g.handoffCheckpointReady = false
		g.forcedLedgerHandoff = false
		return true
	}
	if curr > g.highWaterTokens {
		g.highWaterTokens = curr
	}
	return false
}
