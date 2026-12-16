package session

import (
	"bytes"
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	DefaultReasoningCoalesceBytes = 4 * 1024
	DefaultMaxReasoningLogBytes   = 4 * 1024 * 1024
	ReasoningTruncatedPrefix      = "reasoning_log_truncated:"
	reasoningWarningReserveBytes  = 1024
)

type ReasoningLogGateConfig struct {
	CoalesceBytes int
	MaxBytes      int64
	PrimaryMax    int64
	// EncodedSize returns the actual redacted, JSON-encoded JSONL byte size of one emitted event,
	// including framing. When set, the reasoning sub-quota bounds both raw text and encoded bytes.
	EncodedSize func(runtime.Event) int64
	// EmitMetadata receives structural reasoning records (usage-only records or an oversized
	// truncation warning) that do not fit within the primary reasoning sub-quota so callers can
	// charge them to a separate bounded metadata allowance. When nil, overflow records still use
	// the normal emit callback.
	EmitMetadata func(runtime.Event)
}

// ReasoningLogGate coalesces consecutive assistant reasoning deltas and caps the cumulative
// reasoning contribution emitted to the log pipeline. It preserves strict event ordering by
// flushing pending reasoning before any non-reasoning event, and preserves every TokenUsage
// record even when its reasoning text is coalesced, empty, or over quota.
type ReasoningLogGate struct {
	mu                  sync.Mutex
	coalesceBytes       int
	maxBytes            int64
	encodedSize         func(runtime.Event) int64
	emitMetadata        func(runtime.Event)
	emittedRawBytes     int64
	emittedEncodedBytes int64
	exhausted           bool
	suppressedCount     int64
	buf                 bytes.Buffer
	pending             runtime.Event
	pendingUsages       []runtime.Event
	hasPending          bool
}

func NewReasoningLogGate(cfg ReasoningLogGateConfig) *ReasoningLogGate {
	coalesceBytes, maxBytes := resolveReasoningLogGateConfig(cfg)
	return &ReasoningLogGate{
		coalesceBytes: coalesceBytes,
		maxBytes:      maxBytes,
		encodedSize:   cfg.EncodedSize,
		emitMetadata:  cfg.EmitMetadata,
	}
}

func resolveReasoningLogGateConfig(cfg ReasoningLogGateConfig) (int, int64) {
	coalesceBytes := cfg.CoalesceBytes
	if coalesceBytes <= 0 {
		coalesceBytes = DefaultReasoningCoalesceBytes
	}
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxReasoningLogBytes
	}
	if cfg.PrimaryMax > 0 && maxBytes > cfg.PrimaryMax/4 {
		maxBytes = cfg.PrimaryMax / 4
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	return coalesceBytes, maxBytes
}

// Process routes one event through the gate. Non-reasoning events flush any pending reasoning
// synchronously before being emitted so downstream logs remain strictly ordered.
func (g *ReasoningLogGate) Process(ev runtime.Event, emit func(runtime.Event)) {
	if g == nil || emit == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if ev.Kind != runtime.EventAssistantReasoningDelta {
		g.flushPendingWithCauseLocked(emit, false)
		emit(ev)
		return
	}
	g.processReasoningLocked(ev, emit)
}

// Flush emits any coalesced reasoning tail. Callers invoke it on periodic log ticks and at task
// teardown so the final partial block never remains buffered in memory.
func (g *ReasoningLogGate) Flush(emit func(runtime.Event)) {
	if g == nil || emit == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.flushPendingWithCauseLocked(emit, false)
}

func (g *ReasoningLogGate) processReasoningLocked(ev runtime.Event, emit func(runtime.Event)) {
	if g.exhausted {
		g.dropSuppressedLocked(ev, emit)
		return
	}
	if ev.Text == "" {
		g.processUsageOnlyLocked(ev, emit)
		return
	}
	if g.hasPending && !sameReasoningGroup(g.pending, ev) {
		g.flushPendingWithCauseLocked(emit, false)
	}
	if g.hasPending {
		if ev.Usage != nil {
			g.pendingUsages = append(g.pendingUsages, usageOnlyEvent(ev))
		}
	} else {
		g.startPendingLocked(ev)
	}
	g.appendTextLocked(ev, emit)
}

func (g *ReasoningLogGate) dropSuppressedLocked(ev runtime.Event, emit func(runtime.Event)) {
	if ev.Text != "" {
		g.suppressedCount++
	}
	if ev.Usage != nil {
		g.emitReasoningUsageLocked(usageOnlyEvent(ev), 0, true, emit)
	}
}

func (g *ReasoningLogGate) processUsageOnlyLocked(ev runtime.Event, emit func(runtime.Event)) {
	if ev.Usage == nil {
		return
	}
	if g.hasPending && sameReasoningGroup(g.pending, ev) {
		g.pendingUsages = append(g.pendingUsages, usageOnlyEvent(ev))
		return
	}
	if g.hasPending {
		g.flushPendingWithCauseLocked(emit, false)
	}
	g.emitReasoningUsageLocked(usageOnlyEvent(ev), 0, true, emit)
}

func (g *ReasoningLogGate) startPendingLocked(ev runtime.Event) {
	g.pending = cloneReasoningEvent(ev)
	g.pending.Text = ""
	g.pendingUsages = nil
	g.hasPending = true
}

func (g *ReasoningLogGate) appendTextLocked(ev runtime.Event, emit func(runtime.Event)) {
	remaining := g.maxBytes - g.emittedRawBytes - int64(g.buf.Len())
	if remaining < 0 {
		remaining = 0
	}
	if int64(len(ev.Text)) > remaining {
		g.buf.WriteString(utf8SafePrefix(ev.Text, remaining))
		g.flushPendingWithCauseLocked(emit, true)
		return
	}
	g.buf.WriteString(ev.Text)
	if g.buf.Len() >= g.coalesceBytes {
		g.flushPendingWithCauseLocked(emit, false)
	}
}

func (g *ReasoningLogGate) flushPendingWithCauseLocked(emit func(runtime.Event), forceExhaust bool) {
	if !g.hasPending {
		return
	}
	pending := g.pending
	usages := g.pendingUsages
	text := g.buf.String()
	g.buf.Reset()
	g.pending = runtime.Event{}
	g.pendingUsages = nil
	g.hasPending = false

	textEmitted, truncated := g.emitTextEventLocked(pending, text, emit)
	needWarning := (truncated || forceExhaust) && !g.exhausted
	hold := g.warningHoldLocked(pending, needWarning)
	protectWarning := !needWarning
	if !textEmitted && pending.Usage != nil {
		g.emitReasoningUsageLocked(usageOnlyEvent(pending), hold, protectWarning, emit)
	}
	for _, usage := range usages {
		g.emitReasoningUsageLocked(usage, hold, protectWarning, emit)
	}
	if needWarning {
		g.exhausted = true
		g.suppressedCount++
		g.emitWarningLocked(pending, emit)
	}
}

func (g *ReasoningLogGate) emitTextEventLocked(pending runtime.Event, text string, emit func(runtime.Event)) (bool, bool) {
	if text == "" {
		return false, false
	}
	if g.encodedSize == nil {
		pending.Text = text
		g.emittedRawBytes += int64(len(text))
		emit(pending)
		return true, false
	}
	return g.emitEncodedTextEventLocked(pending, text, emit)
}

func (g *ReasoningLogGate) emitEncodedTextEventLocked(pending runtime.Event, text string, emit func(runtime.Event)) (bool, bool) {
	allowed := g.encodedTextBudgetLocked(pending)
	candidate := pending
	candidate.Text = text
	size := g.encodedSize(candidate)
	if size <= allowed {
		g.recordEncodedEmissionLocked(text, size)
		emit(candidate)
		return true, false
	}
	prefix := g.fitEncodedPrefixLocked(pending, text, allowed)
	if prefix == "" {
		return false, true
	}
	candidate.Text = prefix
	g.recordEncodedEmissionLocked(prefix, g.encodedSize(candidate))
	emit(candidate)
	return true, true
}

func (g *ReasoningLogGate) recordEncodedEmissionLocked(text string, encodedBytes int64) {
	g.emittedRawBytes += int64(len(text))
	g.emittedEncodedBytes += encodedBytes
}

func (g *ReasoningLogGate) encodedTextBudgetLocked(pending runtime.Event) int64 {
	remaining := g.maxBytes - g.emittedEncodedBytes - g.warningReserveLocked(pending)
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (g *ReasoningLogGate) warningReserveLocked(ev runtime.Event) int64 {
	if g.encodedSize == nil {
		return 0
	}
	reserve := g.encodedSize(g.truncationWarningEvent(ev))
	if safe := g.safeWarningReserveLocked(); safe > reserve {
		reserve = safe
	}
	return reserve
}

func (g *ReasoningLogGate) safeWarningReserveLocked() int64 {
	if g.encodedSize == nil {
		return 0
	}
	reserve := g.maxBytes / 4
	if reserve > reasoningWarningReserveBytes {
		reserve = reasoningWarningReserveBytes
	}
	if reserve < 0 {
		return 0
	}
	return reserve
}

func (g *ReasoningLogGate) warningHoldLocked(pending runtime.Event, needWarning bool) int64 {
	if !needWarning || g.encodedSize == nil {
		return 0
	}
	remaining := g.maxBytes - g.emittedEncodedBytes
	if remaining <= 0 {
		return 0
	}
	warningSize := g.encodedSize(g.truncationWarningEvent(pending))
	if warningSize <= remaining {
		return warningSize
	}
	return 0
}

func (g *ReasoningLogGate) emitReasoningUsageLocked(ev runtime.Event, hold int64, protectWarning bool, emit func(runtime.Event)) {
	if g.encodedSize == nil {
		emit(ev)
		return
	}
	reserve := hold
	if protectWarning && reserve == 0 && !g.exhausted {
		reserve = g.safeWarningReserveLocked()
	}
	size := g.encodedSize(ev)
	if g.emittedEncodedBytes+reserve+size <= g.maxBytes {
		g.emittedEncodedBytes += size
		emit(ev)
		return
	}
	g.emitOverflowLocked(ev, emit)
}

func (g *ReasoningLogGate) emitWarningLocked(pending runtime.Event, emit func(runtime.Event)) {
	warning := g.truncationWarningEvent(pending)
	if g.encodedSize == nil {
		emit(warning)
		return
	}
	size := g.encodedSize(warning)
	if g.emittedEncodedBytes+size <= g.maxBytes {
		g.emittedEncodedBytes += size
		emit(warning)
		return
	}
	g.emitOverflowLocked(warning, emit)
}

func (g *ReasoningLogGate) emitOverflowLocked(ev runtime.Event, emit func(runtime.Event)) {
	if g.emitMetadata != nil {
		g.emitMetadata(ev)
		return
	}
	emit(ev)
}

func (g *ReasoningLogGate) fitEncodedPrefixLocked(pending runtime.Event, text string, allowed int64) string {
	probe := pending
	probe.Text = ""
	if allowed <= 0 || g.encodedSize(probe) > allowed {
		return ""
	}
	lo, hi := 0, len(text)
	for lo < hi {
		mid := utf8CutBefore(text, (lo+hi+1)/2)
		if mid <= lo {
			mid = utf8NextBoundary(text, lo)
		}
		if mid > hi {
			break
		}
		probe.Text = text[:mid]
		if g.encodedSize(probe) <= allowed {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return text[:lo]
}

func (g *ReasoningLogGate) truncationWarningEvent(ev runtime.Event) runtime.Event {
	return runtime.Event{
		Kind:              runtime.EventSessionWarning,
		TimestampUnixNano: ev.TimestampUnixNano,
		SessionRole:       ev.SessionRole,
		Round:             ev.Round,
		SessionID:         ev.SessionID,
		Model:             ev.Model,
		Text: fmt.Sprintf(
			"%s assistant_reasoning_delta reached %d bytes sub-quota; further raw reasoning deltas suppressed to preserve >=75%% log capacity for tool calls and outputs",
			ReasoningTruncatedPrefix, g.maxBytes),
	}
}

func sameReasoningGroup(a, b runtime.Event) bool {
	return a.SessionRole == b.SessionRole &&
		a.Round == b.Round &&
		a.SessionID == b.SessionID &&
		a.MessageID == b.MessageID
}

func usageOnlyEvent(ev runtime.Event) runtime.Event {
	cloned := cloneReasoningEvent(ev)
	cloned.Text = ""
	cloned.ArgumentsJSON = nil
	cloned.ResultJSON = nil
	cloned.RawSDKEventJSON = nil
	cloned.ContextPressure = nil
	return cloned
}

func cloneReasoningEvent(ev runtime.Event) runtime.Event {
	if ev.Usage != nil {
		usage := *ev.Usage
		ev.Usage = &usage
	}
	return ev
}

func utf8SafePrefix(text string, maxBytes int64) string {
	if maxBytes <= 0 {
		return ""
	}
	if int64(len(text)) <= maxBytes {
		return text
	}
	return text[:utf8CutBefore(text, int(maxBytes))]
}

func utf8CutBefore(text string, limit int) int {
	if limit >= len(text) {
		return len(text)
	}
	if limit <= 0 {
		return 0
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return limit
}

func utf8NextBoundary(text string, pos int) int {
	if pos >= len(text) {
		return len(text)
	}
	pos++
	for pos < len(text) && !utf8.RuneStart(text[pos]) {
		pos++
	}
	return pos
}
