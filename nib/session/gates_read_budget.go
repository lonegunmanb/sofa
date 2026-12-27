package session

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

type inFlightReadRecord struct {
	canonicalReadKey string
	commandPreview   string
	toolName         string
	category         runtime.ToolCategory
	argsJSON         []byte
	recordFactRead   bool
	exemptScratchpad bool
}

const eventFallbackHookPrefix = "event-"

// provisionalVerifierRefill captures the minimal state needed to reverse a
// verifier refill awarded by an event fallback if the definitive PostToolUse
// later reports failure.
type provisionalVerifierRefill struct {
	digest             string
	tokensAdded        int
	probationBefore    int
	verifierUsedBefore string
	reconciled         bool
}

// sampledWorkspaceSnapshot pairs a probe result with the ordering slot assigned
// before sampling so an older probe can never overwrite a newer digest.
type sampledWorkspaceSnapshot struct {
	snapshot WorkspaceSnapshot
	seq      uint64
}

// pendingPostCompletion correlates an event-first settlement with the
// definitive PostToolUse report for the same non-host tool call.
type pendingPostCompletion struct {
	keys           []string
	advisory       string
	stallAdvisory  string
	commandPreview string
	verifier       *provisionalVerifierRefill
	factRead       *pendingFactRead
	actionID       uint64
	seq            uint64
}

// pendingFactRead retains admission metadata from an event-fallback completion until the
// definitive PostToolUse arrives. The ledger is refreshed only when either the definitive report
// succeeds or a normal turn boundary confirms that no definitive failure followed.
type pendingFactRead struct {
	toolName       string
	argsJSON       []byte
	commandPreview string
	provisionalOK  bool
	mutationEpoch  uint64
}

// SeedWorkspaceBaseline samples the initial workspace fingerprint and seeds the read-only
// bucket and duplicate-read lock with that baseline. It must run before the first tool call.
func (g *GateController) SeedWorkspaceBaseline(ctx context.Context) {
	sampled := g.sampleWorkspaceSnapshot(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	digest, obsolete := g.resolveWorkspaceSnapshotLocked(sampled)
	if obsolete || digest == "" {
		return
	}
	if g.readBucket != nil {
		g.readBucket.SeedInitialDigest(digest)
	}
	if g.readDedup != nil {
		g.readDedup.OnDigestChanged(digest)
	}
}

func (g *GateController) sampleWorkspaceSnapshot(ctx context.Context) sampledWorkspaceSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	g.mu.Lock()
	probe := g.workspaceProbe
	if probe == nil {
		g.mu.Unlock()
		return sampledWorkspaceSnapshot{}
	}
	g.nextWorkspaceProbeSeq++
	seq := g.nextWorkspaceProbeSeq
	g.mu.Unlock()
	snap, err := probe.Snapshot(ctx, WorkspaceProbeRequest{})
	if err != nil {
		g.emitEvents([]runtime.Event{{
			Kind:         runtime.EventSessionWarning,
			Text:         fmt.Sprintf("workspace probe failed; continuing without physical fingerprint: %v", err),
			ErrorMessage: err.Error(),
		}})
		return sampledWorkspaceSnapshot{seq: seq}
	}
	return sampledWorkspaceSnapshot{snapshot: snap, seq: seq}
}

// resolveWorkspaceSnapshotLocked accepts a newer probe and identifies an older probe from a
// different snapshot. Missing probes return an empty digest so callers still charge the current
// snapshot, while older probes matching the current digest remain valid concurrent completions.
func (g *GateController) resolveWorkspaceSnapshotLocked(sampled sampledWorkspaceSnapshot) (digest string, obsolete bool) {
	if sampled.seq == 0 || sampled.snapshot.Digest == "" {
		return "", false
	}
	if sampled.seq > g.lastWorkspaceProbeSeq {
		previousDigest := g.lastWorkspaceDigest
		previousChanged := g.lastChangedFiles
		g.lastWorkspaceProbeSeq = sampled.seq
		g.lastWorkspaceDigest = sampled.snapshot.Digest
		if g.factLedger != nil {
			g.factLedger.ObserveSnapshot(previousChanged, sampled.snapshot)
		}
		g.lastChangedFiles = append([]string(nil), sampled.snapshot.ChangedFiles...)
		if workspaceSnapshotMutated(previousDigest, sampled.snapshot.Digest, previousChanged, sampled.snapshot.ChangedFiles) {
			g.factMutationEpoch++
		}
		return sampled.snapshot.Digest, false
	}
	if sampled.snapshot.Digest != g.lastWorkspaceDigest {
		return "", true
	}
	return sampled.snapshot.Digest, false
}

func workspaceSnapshotMutated(prevDigest, nextDigest string, prevChanged, nextChanged []string) bool {
	if prevDigest != "" && prevDigest != nextDigest {
		return true
	}
	return nextDigest != "" && !slices.Equal(prevChanged, nextChanged)
}

func (g *GateController) preToolReadGuardLocked(
	input runtime.PreToolUseInput,
	additionalCtx string,
	existingReservation bool,
) (bool, *runtime.PreToolUseOutput) {
	if deny := g.readOnlyPreToolDenyLocked(input, existingReservation, additionalCtx); deny != nil {
		return false, deny
	}
	if existingReservation || g.isExemptProtocolToolLocked(input.ToolName) {
		return false, nil
	}
	readKey, isPureRead := BuildCanonicalReadKey(
		input.Category,
		input.ToolName,
		input.ArgumentsJSON,
		input.CommandPreview,
	)
	if isPureRead && g.readDedup != nil {
		if allow, reason := g.readDedup.CheckBefore(readKey); !allow {
			return false, g.preToolReadDenyLocked(reason, additionalCtx)
		}
	}
	if g.readBucket != nil {
		allow, reason, _, exempt := g.readBucket.AdmitWithScratchpad(
			input.Category,
			input.ToolName,
			input.CommandPreview,
		)
		if !allow {
			return false, g.preToolReadDenyLocked(reason, additionalCtx)
		}
		return exempt, nil
	}
	return false, nil
}

func (g *GateController) preToolReadDenyLocked(reason, additionalCtx string) *runtime.PreToolUseOutput {
	out := runtime.PreToolUseOutput{
		Allow:             false,
		DenyReason:        g.attachPendingAdvisoryOnDenyLocked(reason),
		AdditionalContext: additionalCtx,
	}
	return &out
}

func (g *GateController) preToolLockedPhaseDenial() runtime.PreToolUseOutput {
	g.mu.Lock()
	reason := g.lockedPhaseToolLockDenialReasonLocked()
	g.mu.Unlock()
	return g.denyPreToolUse(reason, "")
}

// PostToolUseContext releases post-tool reservations, settles the read-only budget against a
// fresh workspace snapshot, and delivers advisories either synchronously or through the pending
// buffer when the harness cannot inject PostToolUse context.
func (g *GateController) PostToolUseContext(
	ctx context.Context,
	input runtime.PostToolUseInput,
) (runtime.PostToolUseOutput, error) {
	g.TouchActivity()
	eventFallback := isEventFallbackPostInput(input)
	g.mu.Lock()
	release := g.releaseNonHostCompletionLocked(input)
	if release.settle {
		g.markReadSettledLocked(release.keys)
		g.settlingNonHost++
	}
	g.syncToolsIdleLocked()
	g.mu.Unlock()
	if !release.settle {
		g.mu.Lock()
		advisory := g.reconcilePostCompletionLocked(input, release.keys)
		g.mu.Unlock()
		return runtime.PostToolUseOutput{AdditionalContext: advisory}, nil
	}

	sampled := g.sampleWorkspaceSnapshot(ctx)
	g.mu.Lock()
	advisory, stallAdvisory, refill, factRead, actionID := g.settleNonHostReadBudgetLocked(
		input,
		release.meta,
		sampled,
		eventFallback,
	)
	supportsContext := g.supportsPostToolContext
	if eventFallback {
		entryAdvisory := ""
		if supportsContext {
			entryAdvisory = advisory
		}
		commandPreview := release.meta.commandPreview
		if commandPreview == "" {
			commandPreview = input.CommandPreview
		}
		g.rememberPendingPostCompletionLocked(
			release.keys, entryAdvisory, stallAdvisory, commandPreview, refill, factRead, actionID,
		)
	}
	if advisory != "" && !supportsContext {
		g.queuePendingAdvisoryLocked(advisory)
	}
	g.settlingNonHost--
	handoffPreempt := false
	if !release.meta.exemptScratchpad {
		handoffPreempt = g.finishHandoffAfterToolLocked(false)
	}
	if handoffPreempt {
		g.signalPreempt(TurnPreemptContextHandoff)
	}
	g.syncToolsIdleLocked()
	g.mu.Unlock()
	if advisory == "" || !supportsContext {
		return runtime.PostToolUseOutput{}, nil
	}
	return runtime.PostToolUseOutput{AdditionalContext: advisory}, nil
}

func isEventFallbackPostInput(input runtime.PostToolUseInput) bool {
	callID := strings.TrimSpace(input.ToolCallID)
	if callID == "" {
		return false
	}
	return strings.TrimSpace(input.HookCallID) == eventFallbackHookPrefix+callID
}

func (g *GateController) reconcilePostCompletionLocked(
	input runtime.PostToolUseInput,
	releaseKeys []string,
) string {
	keys := releaseKeys
	if len(keys) == 0 {
		if key := correlationKey(input.ToolCallID); key != "" {
			keys = []string{key}
		}
	}
	entry := g.takePendingPostCompletionLocked(keys)
	if entry == nil {
		return ""
	}
	if entry.factRead != nil && input.Succeeded {
		g.recordPendingFactReadLocked(entry.factRead)
	}
	if entry.actionID != 0 && g.factLedger != nil {
		g.factLedger.reconcileTrackedAction(entry.actionID, input.Succeeded, input.HasExitCode, input.ExitCode)
	}
	qualifies := verifierQualifiesForRefill(input.Succeeded, input.HasExitCode, input.ExitCode)
	reconciled := entry.verifier != nil && !qualifies && g.readBucket != nil
	reconcileAdvisory := ""
	updatedStall := ""
	if reconciled {
		reconcileAdvisory = g.readBucket.reconcileFailedVerifierLocked(entry.verifier)
		updatedStall = g.postCommitStallAdvisoryLocked()
	}
	if entry.verifier == nil && qualifies && g.readBucket != nil {
		preview := entry.commandPreview
		if preview == "" {
			preview = input.CommandPreview
		}
		g.readBucket.awardVerifierRefill(input.Succeeded, input.HasExitCode, input.ExitCode, preview)
	}
	if !g.supportsPostToolContext {
		if reconciled {
			g.replacePendingAdvisoryPartLocked(entry.stallAdvisory, updatedStall)
		}
		g.queuePendingAdvisoryLocked(reconcileAdvisory)
		return ""
	}
	advisory := entry.advisory
	if reconciled {
		advisory = replaceAdvisoryPart(advisory, entry.stallAdvisory, updatedStall)
	}
	if reconcileAdvisory != "" && !strings.Contains(advisory, reconcileAdvisory) {
		advisory = appendContext(advisory, reconcileAdvisory)
	}
	return advisory
}

func (g *GateController) rememberPendingPostCompletionLocked(
	keys []string,
	advisory string,
	stallAdvisory string,
	commandPreview string,
	refill *provisionalVerifierRefill,
	factRead *pendingFactRead,
	actionID uint64,
) {
	advisory = strings.TrimSpace(advisory)
	stallAdvisory = strings.TrimSpace(stallAdvisory)
	commandPreview = strings.TrimSpace(commandPreview)
	verifierPending := ClassifyShellCommand(commandPreview) == ShellCommandVerifier
	if len(keys) == 0 ||
		(advisory == "" && refill == nil && factRead == nil && actionID == 0 && !verifierPending) {
		return
	}
	if g.pendingPostCompletions == nil {
		g.pendingPostCompletions = make(map[string]*pendingPostCompletion)
	}
	g.nextPostCompletionSeq++
	entry := &pendingPostCompletion{
		keys:           append([]string(nil), keys...),
		advisory:       advisory,
		stallAdvisory:  stallAdvisory,
		commandPreview: commandPreview,
		verifier:       refill,
		factRead:       factRead,
		actionID:       actionID,
		seq:            g.nextPostCompletionSeq,
	}
	for _, key := range entry.keys {
		if key != "" {
			g.pendingPostCompletions[key] = entry
		}
	}
}

func (g *GateController) takePendingPostCompletionLocked(keys []string) *pendingPostCompletion {
	for _, key := range keys {
		if key == "" {
			continue
		}
		if entry := g.pendingPostCompletions[key]; entry != nil {
			g.deletePendingPostCompletionLocked(entry)
			return entry
		}
	}
	return nil
}

func (g *GateController) deletePendingPostCompletionLocked(entry *pendingPostCompletion) {
	if entry == nil {
		return
	}
	for _, key := range entry.keys {
		if g.pendingPostCompletions[key] == entry {
			delete(g.pendingPostCompletions, key)
		}
	}
}

func (g *GateController) drainPendingEventAdvisoriesLocked() {
	if len(g.pendingPostCompletions) == 0 {
		return
	}
	entries := make([]*pendingPostCompletion, 0, len(g.pendingPostCompletions))
	seen := make(map[*pendingPostCompletion]struct{}, len(g.pendingPostCompletions))
	for _, entry := range g.pendingPostCompletions {
		if entry == nil || entry.advisory == "" {
			continue
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seq < entries[j].seq })
	for _, entry := range entries {
		g.queuePendingAdvisoryLocked(entry.advisory)
		entry.advisory = ""
		if entry.verifier == nil && entry.factRead == nil && entry.actionID == 0 {
			g.deletePendingPostCompletionLocked(entry)
		}
	}
}

func (g *GateController) flushProvisionalFactReadsLocked() {
	if g.factLedger == nil || len(g.pendingPostCompletions) == 0 {
		return
	}
	seen := make(map[*pendingPostCompletion]struct{}, len(g.pendingPostCompletions))
	for _, entry := range g.pendingPostCompletions {
		if entry == nil || entry.factRead == nil || !entry.factRead.provisionalOK {
			continue
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		g.recordPendingFactReadLocked(entry.factRead)
	}
}

func (g *GateController) recordPendingFactReadLocked(factRead *pendingFactRead) {
	if factRead == nil || g.factLedger == nil {
		return
	}
	if factRead.mutationEpoch == g.factMutationEpoch {
		g.factLedger.RecordRead(factRead.toolName, factRead.argsJSON, factRead.commandPreview)
		return
	}
	g.factLedger.recordStaleRead(factRead.toolName, factRead.argsJSON, factRead.commandPreview)
}

func (g *GateController) settleNonHostReadBudgetLocked(
	input runtime.PostToolUseInput,
	meta inFlightReadRecord,
	sampled sampledWorkspaceSnapshot,
	provisional bool,
) (string, string, *provisionalVerifierRefill, *pendingFactRead, uint64) {
	isProtocol := g.isExemptProtocolToolLocked(input.ToolName)
	digest, obsolete := g.resolveWorkspaceSnapshotLocked(sampled)
	if obsolete {
		return "", "", nil, nil, 0
	}
	if digest != "" && g.readDedup != nil {
		g.readDedup.OnDigestChanged(digest)
	}
	var parts []string
	var refill *provisionalVerifierRefill
	if g.readBucket != nil && !meta.exemptScratchpad {
		commandPreview := meta.commandPreview
		if commandPreview == "" {
			commandPreview = input.CommandPreview
		}
		var bucketAdvisory string
		if provisional {
			bucketAdvisory, refill = g.readBucket.settleTracked(
				input.Succeeded,
				input.HasExitCode,
				input.ExitCode,
				digest,
				commandPreview,
				isProtocol,
			)
		} else {
			bucketAdvisory, _ = g.readBucket.SettleWithExitCode(
				input.Succeeded,
				input.HasExitCode,
				input.ExitCode,
				digest,
				commandPreview,
				isProtocol,
			)
		}
		parts = appendAdvisory(parts, bucketAdvisory)
	}
	if g.readDedup != nil && meta.canonicalReadKey != "" {
		parts = appendAdvisory(parts, g.readDedup.RecordAfter(meta.canonicalReadKey))
	}
	factRead := g.settleFactReadLocked(input, meta, provisional)
	actionID := g.recordFactActionLocked(input, meta, provisional)
	stallAdvisory := ""
	if !isProtocol && !meta.exemptScratchpad {
		stallAdvisory = g.postCommitStallAdvisoryLocked()
		parts = appendAdvisory(parts, stallAdvisory)
	}
	return strings.Join(parts, "\n"), stallAdvisory, refill, factRead, actionID
}

func (m inFlightReadRecord) factReadIdentity(input runtime.PostToolUseInput) (string, string) {
	toolName := m.toolName
	if toolName == "" {
		toolName = input.ToolName
	}
	commandPreview := m.commandPreview
	if commandPreview == "" {
		commandPreview = input.CommandPreview
	}
	return toolName, commandPreview
}

func (g *GateController) recordCompletedFactReadLocked(input runtime.PostToolUseInput, meta inFlightReadRecord) {
	if g.factLedger == nil || !input.Succeeded || !meta.recordFactRead {
		return
	}
	toolName, commandPreview := meta.factReadIdentity(input)
	g.factLedger.RecordRead(toolName, meta.argsJSON, commandPreview)
}

func (g *GateController) settleFactReadLocked(
	input runtime.PostToolUseInput,
	meta inFlightReadRecord,
	provisional bool,
) *pendingFactRead {
	if g.factLedger == nil || !meta.recordFactRead {
		return nil
	}
	if !provisional {
		g.recordCompletedFactReadLocked(input, meta)
		return nil
	}
	toolName, commandPreview := meta.factReadIdentity(input)
	return &pendingFactRead{
		toolName:       toolName,
		argsJSON:       append([]byte(nil), meta.argsJSON...),
		commandPreview: commandPreview,
		provisionalOK:  input.Succeeded,
		mutationEpoch:  g.factMutationEpoch,
	}
}

func (g *GateController) recordFactActionLocked(
	input runtime.PostToolUseInput,
	meta inFlightReadRecord,
	provisional bool,
) uint64 {
	if g.isExemptProtocolToolLocked(input.ToolName) || g.factLedger == nil {
		return 0
	}
	commandPreview := meta.commandPreview
	if commandPreview == "" {
		commandPreview = input.CommandPreview
	}
	category := meta.category
	if category == runtime.ToolCategoryUnspecified && isKnownWriteTool(input.ToolName) {
		category = runtime.ToolCategoryWrite
	}
	if category == runtime.ToolCategoryWrite {
		g.factMutationEpoch++
	}
	if provisional {
		return g.factLedger.recordTrackedAction(
			category,
			input.ToolName,
			meta.argsJSON,
			commandPreview,
			input.Succeeded,
			input.HasExitCode,
			input.ExitCode,
		)
	}
	g.factLedger.RecordAction(
		category,
		input.ToolName,
		meta.argsJSON,
		commandPreview,
		input.Succeeded,
		input.HasExitCode,
		input.ExitCode,
	)
	return 0
}

func (b *CappedReadOnlyBucket) settleTracked(
	succeeded bool,
	hasExitCode bool,
	exitCode int32,
	newDigest, commandPreview string,
	isProtocol bool,
) (string, *provisionalVerifierRefill) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureDefaultsLocked()
	if isProtocol || b.isExemptSessionLocked() {
		return "", nil
	}
	if b.applyDigestMutationLocked(newDigest) {
		return "", nil
	}
	if refill := b.recordProvisionalVerifierRefillLocked(
		succeeded, hasExitCode, exitCode, commandPreview,
	); refill != nil {
		return "", refill
	}
	advisory, _ := b.settleNoProgressLocked()
	return advisory, nil
}

func (b *CappedReadOnlyBucket) recordProvisionalVerifierRefillLocked(
	succeeded bool,
	hasExitCode bool,
	exitCode int32,
	commandPreview string,
) *provisionalVerifierRefill {
	if !verifierQualifiesForRefill(succeeded, hasExitCode, exitCode) ||
		b.currentDigest == "" ||
		b.verifierUsedAtDigest == b.currentDigest {
		return nil
	}
	if ClassifyShellCommand(commandPreview) != ShellCommandVerifier {
		return nil
	}
	beforeTokens := b.tokens
	refill := &provisionalVerifierRefill{
		digest:             b.currentDigest,
		probationBefore:    b.probationUsed,
		verifierUsedBefore: b.verifierUsedAtDigest,
	}
	if !b.applyFreshVerifierRefillLocked(succeeded, hasExitCode, exitCode, commandPreview) {
		return nil
	}
	refill.tokensAdded = b.tokens - beforeTokens
	return refill
}

func (b *CappedReadOnlyBucket) reconcileFailedVerifierLocked(refill *provisionalVerifierRefill) string {
	if refill == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if refill.reconciled {
		return ""
	}
	refill.reconciled = true
	if b.currentDigest != refill.digest {
		return ""
	}
	if refill.tokensAdded > 0 {
		if b.tokens >= refill.tokensAdded {
			b.tokens -= refill.tokensAdded
		} else {
			b.tokens = 0
		}
	}
	if b.probationUsed == 0 {
		b.probationUsed = refill.probationBefore
	}
	if b.verifierUsedAtDigest == refill.digest {
		b.verifierUsedAtDigest = refill.verifierUsedBefore
	}
	advisory, _ := b.settleNoProgressLocked()
	return advisory
}

func (g *GateController) hostToolReadGuardLocked(
	toolName string,
	argsJSON []byte,
	kind HostToolKind,
	interjectionCtx string,
) *runtime.ToolOutput {
	cat, ok := hostToolReadCategory(kind)
	protocolExempt := g.isExemptProtocolHostToolLocked(toolName, kind)
	if !ok || protocolExempt {
		return nil
	}
	readKey, isPureRead := BuildCanonicalReadKey(cat, toolName, argsJSON, "")
	if isPureRead && g.readDedup != nil {
		if allow, reason := g.readDedup.CheckBefore(readKey); !allow {
			out := gateDenyFailure(appendContext(reason, interjectionCtx))
			return &out
		}
	}
	if g.readBucket != nil {
		if allow, reason, _ := g.readBucket.AdmitHostTool(cat, toolName, "", protocolExempt); !allow {
			out := gateDenyFailure(appendContext(reason, interjectionCtx))
			return &out
		}
	}
	return nil
}

func hostToolReadCategory(kind HostToolKind) (runtime.ToolCategory, bool) {
	switch kind {
	case HostToolReadOnly:
		return runtime.ToolCategoryRead, true
	case HostToolBusiness:
		return runtime.ToolCategoryUnspecified, true
	default:
		return runtime.ToolCategoryUnspecified, false
	}
}

func (g *GateController) settleHostReadBudgetLocked(
	toolName string,
	argsJSON []byte,
	kind HostToolKind,
	succeeded bool,
	sampled sampledWorkspaceSnapshot,
) string {
	cat, nonProtocol := hostToolReadCategory(kind)
	if !nonProtocol || g.isExemptProtocolHostToolLocked(toolName, kind) {
		return ""
	}
	readKey, _ := BuildCanonicalReadKey(cat, toolName, argsJSON, "")
	digest, obsolete := g.resolveWorkspaceSnapshotLocked(sampled)
	if obsolete {
		return ""
	}
	if digest != "" && g.readDedup != nil {
		g.readDedup.OnDigestChanged(digest)
	}
	if kind == HostToolReadOnly && succeeded && g.factLedger != nil {
		g.factLedger.RecordRead(toolName, argsJSON, "")
	}
	var parts []string
	if g.readBucket != nil {
		advisory, _ := g.readBucket.Settle(succeeded, digest, "", false)
		parts = appendAdvisory(parts, advisory)
	}
	if g.readDedup != nil && readKey != "" {
		parts = appendAdvisory(parts, g.readDedup.RecordAfter(readKey))
	}
	parts = appendAdvisory(parts, g.postCommitStallAdvisoryLocked())
	return strings.Join(parts, "\n")
}

func (g *GateController) postCommitStallAdvisoryLocked() string {
	calls := g.callsSinceLastMutationLocked()
	soft, hard := g.resolvedPostCommitStallThresholdsLocked()
	if calls >= hard {
		return g.postCommitStallHardWarning(calls)
	}
	if calls >= soft {
		return g.postCommitStallSoftWarning(calls)
	}
	return ""
}

func (g *GateController) callsSinceLastMutationLocked() int {
	if g.readBucket == nil {
		return 0
	}
	return g.readBucket.CallsSinceLastMutation()
}

func (g *GateController) queuePendingAdvisoryLocked(advisory string) {
	advisory = strings.TrimSpace(advisory)
	if advisory == "" {
		return
	}
	if g.pendingAdvisoryContext == "" {
		g.pendingAdvisoryContext = advisory
		return
	}
	if strings.Contains(g.pendingAdvisoryContext, advisory) {
		return
	}
	g.pendingAdvisoryContext = appendContext(g.pendingAdvisoryContext, advisory)
}

func (g *GateController) removePendingAdvisoryLocked(advisory string) {
	g.pendingAdvisoryContext = removeAdvisoryPart(g.pendingAdvisoryContext, advisory)
}

func (g *GateController) removePendingHandoffAdvisoryLocked() {
	advisories := []string{handoffDrainingAdvisory, g.handoffDrainingAdvisoryLocked()}
	for _, advisory := range advisories {
		if strings.TrimSpace(advisory) == "" {
			continue
		}
		g.removePendingAdvisoryLocked(advisory)
		for _, entry := range g.pendingPostCompletions {
			if entry == nil || entry.advisory == "" {
				continue
			}
			entry.advisory = removeAdvisoryPart(entry.advisory, advisory)
		}
	}
}

func (g *GateController) replacePendingAdvisoryPartLocked(oldPart, newPart string) {
	oldPart = strings.TrimSpace(oldPart)
	newPart = strings.TrimSpace(newPart)
	if oldPart == newPart {
		return
	}
	if oldPart != "" {
		g.pendingAdvisoryContext = removeAdvisoryPart(g.pendingAdvisoryContext, oldPart)
	}
	g.queuePendingAdvisoryLocked(newPart)
}

func replaceAdvisoryPart(advisory, oldPart, newPart string) string {
	advisory = strings.TrimSpace(advisory)
	oldPart = strings.TrimSpace(oldPart)
	newPart = strings.TrimSpace(newPart)
	if oldPart != "" && strings.Contains(advisory, oldPart) {
		return strings.TrimSpace(strings.Replace(advisory, oldPart, newPart, 1))
	}
	if newPart != "" && !strings.Contains(advisory, newPart) {
		return appendContext(advisory, newPart)
	}
	return advisory
}

func removeAdvisoryPart(existing, target string) string {
	existing = strings.TrimSpace(existing)
	target = strings.TrimSpace(target)
	if existing == "" || target == "" {
		return existing
	}
	if strings.Contains(target, "\n\n") && strings.Contains(existing, target) {
		trimmed := strings.TrimSpace(strings.Replace(existing, target, "", 1))
		for strings.Contains(trimmed, "\n\n\n") {
			trimmed = strings.ReplaceAll(trimmed, "\n\n\n", "\n\n")
		}
		return trimmed
	}
	blocks := strings.Split(existing, "\n\n")
	kept := make([]string, 0, len(blocks))
	for _, block := range blocks {
		block = strings.TrimSpace(block)
		if block == target {
			continue
		}
		if strings.Contains(block, target) {
			block = strings.TrimSpace(strings.Replace(block, target, "", 1))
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

func (g *GateController) consumePendingAdvisoryLocked() string {
	g.drainPendingEventAdvisoriesLocked()
	g.refreshPendingCompactionRecoveryLocked()
	pending := g.pendingAdvisoryContext
	g.pendingAdvisoryContext = ""
	g.pendingCompactionRecovery = false
	g.pendingCompactionFactBlock = ""
	g.pendingCompactionDiaryBlock = ""
	return pending
}

func (g *GateController) attachPendingAdvisoryOnDenyLocked(reason string) string {
	if !g.denyFeedbackMode.EffectiveInline() {
		return reason
	}
	pending := strings.TrimSpace(g.consumePendingAdvisoryLocked())
	if pending == "" {
		return reason
	}
	return appendContext(reason, pending)
}

func (g *GateController) consumePendingForAllowLocked(additionalCtx string) string {
	if !g.supportsPostToolContext {
		// Without PostToolUse context injection the pending advisory must survive
		// until the next host-tool return or a single PreToolUse denial delivers it.
		return additionalCtx
	}
	if !g.denyFeedbackMode.EffectiveInline() {
		return additionalCtx
	}
	return appendContext(additionalCtx, g.consumePendingAdvisoryLocked())
}

func (g *GateController) appendPendingAdvisoryToToolOutput(out *runtime.ToolOutput) {
	if out == nil {
		return
	}
	g.mu.Lock()
	pending := strings.TrimSpace(g.consumePendingAdvisoryLocked())
	g.mu.Unlock()
	if pending != "" {
		out.TextResultForLLM = appendContext(out.TextResultForLLM, pending)
	}
}

// preToolExistingSlot returns the already-admitted slot correlated with input,
// if any, so a second observation channel (HOOK + PERMISSION) reuses the single
// reservation instead of charging the read bucket twice.
func (a *turnGateAdapter) preToolExistingSlot(input runtime.PreToolUseInput) (*adapterSlot, bool) {
	if a == nil {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	obs := a.preToolObservationLocked(input, false)
	_, res := domain.CorrelateObservation(a.domainConfigLocked(), a.preCorrelationSlotsLocked(obs), obs)
	if res.Matched {
		slot, ok := a.slots[res.SlotID]
		return slot, ok
	}
	if slot := a.escalationExistingSlotLocked(obs); slot != nil {
		return slot, true
	}
	return nil, false
}

// removeSlotForPreToolDeny removes the correlated slot when an escalated
// read-only denial aborts a previously admitted call and returns it once.
func (a *turnGateAdapter) removeSlotForPreToolDeny(
	input runtime.PreToolUseInput,
	slot *adapterSlot,
) *adapterSlot {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	var removed *adapterSlot
	if slot != nil {
		if current, ok := a.slots[slot.actorKey]; ok {
			a.removeSlotLocked(current)
			removed = current
		}
	}
	if removed == nil {
		obs := a.preToolObservationLocked(input, false)
		_, res := domain.CorrelateObservation(a.domainConfigLocked(), a.domainSlotsLocked(), obs)
		if res.Matched {
			if current, ok := a.slots[res.SlotID]; ok {
				a.removeSlotLocked(current)
				removed = current
			}
		}
	}
	a.mu.Unlock()
	if removed != nil {
		a.observePost(removed.actorKey)
	}
	return removed
}

// bindSession injects the opened harness session's v2 builtin manifest, dynamic
// host-tool namespace, and Flush hook into the TurnGate adapter.
func (a *turnGateAdapter) bindSession(
	sess runtime.Session,
	caps runtime.Capabilities,
	namespace runtime.HostToolNamespace,
) {
	if a == nil {
		return
	}
	trimmedNamespace := strings.TrimSpace(string(namespace))
	if trimmedNamespace == "" {
		trimmedNamespace = runtime.DefaultHostToolNamespace
	}
	a.mu.Lock()
	clear(a.deniedCalls)
	a.hostToolNamespace = trimmedNamespace
	if caps.ProtocolVersion == 2 {
		a.manifest.Builtins = buildBuiltinManifest(turnGateAdapterConfig{
			BuiltinTools:    caps.BuiltinTools,
			ProtocolVersion: caps.ProtocolVersion,
		})
		a.protocolVersion = caps.ProtocolVersion
	}
	if flusher, ok := sess.(runtime.Flusher); ok && flusher != nil {
		a.flushHook = flusher.Flush
	}
	shouldRebuild := a.actor != nil && len(a.slots) == 0
	oldActor := a.actor
	if shouldRebuild {
		a.actor = a.newActorLocked()
	}
	a.mu.Unlock()
	if shouldRebuild && oldActor != nil {
		oldActor.Close()
	}
}

// BindSession applies the opened session's capabilities, builtin manifest,
// host-tool namespace, and Flush method to the gate controller.
func (g *GateController) BindSession(
	sess runtime.Session,
	caps runtime.Capabilities,
	namespace runtime.HostToolNamespace,
) {
	if g == nil {
		return
	}
	g.SetCapabilities(caps)
	if g.turnGate != nil {
		g.turnGate.bindSession(sess, caps, namespace)
	}
}

// BindSessionTransport applies only the session transport hooks (dynamic
// host-tool namespace and Flush) without overwriting capabilities.
func (g *GateController) BindSessionTransport(
	sess runtime.Session,
	namespace runtime.HostToolNamespace,
) {
	if g == nil || g.turnGate == nil {
		return
	}
	g.turnGate.bindSession(sess, runtime.Capabilities{}, namespace)
}

func appendAdvisory(parts []string, advisory string) []string {
	advisory = strings.TrimSpace(advisory)
	if advisory == "" {
		return parts
	}
	return append(parts, advisory)
}
