package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/blob"
)

type qcLedgerSnapshot struct {
	Criteria                      map[string]string `json:"criteria"`
	CurrentRound                  int               `json:"current_round,omitempty"`
	PriorAuditRounds              int               `json:"prior_audit_rounds,omitempty"`
	FreezeBaselineRound           int               `json:"freeze_baseline_round,omitempty"`
	LastGrantedWritablePathsCount int               `json:"last_granted_writable_paths_count,omitempty"`
	LastHintUpdateEffectiveRound  int               `json:"last_hint_update_effective_round,omitempty"`
	LastAuditedSHA                string            `json:"last_audited_sha,omitempty"`
	NextSeq                       int               `json:"next_seq"`
	History                       []QCIssue         `json:"history"`
	ArbitrationExecuted           bool              `json:"arbitration_executed,omitempty"`
	ArbitrationsUsed              int               `json:"arbitrations_used,omitempty"`
	PendingFreshQC                bool              `json:"pending_fresh_qc,omitempty"`
	ConsecutivePedanticRounds     int               `json:"consecutive_pedantic_rounds,omitempty"`
	QCCircuitBroken               bool              `json:"qc_circuit_broken,omitempty"`
	QCReprosSnapshot              *blob.ObjectMeta  `json:"qc_repros_snapshot,omitempty"`
}

// QCRoundGateConfig configures host-side convergence enforcement on QCLedger for a single QC round.
type QCRoundGateConfig struct {
	Policy        ConvergencePolicy
	DeltaSpans    DeltaLineSet
	WorkspaceRoot string
	ArtifactsRoot string
	Enforce       bool
}

// QCLedger is a thread-safe host-owned cross-round QC issue ledger.
type QCLedger struct {
	mu                            sync.Mutex
	criteria                      map[string]string
	nextSeq                       int
	history                       []QCIssue
	byID                          map[string]int
	openIDs                       []string
	currentRound                  int
	priorAuditRounds              int
	freezeBaselineRound           int
	lastGrantedWritablePathsCount int
	lastHintUpdateEffectiveRound  int
	lastAuditedSHA                string
	roundGate                     QCRoundGateConfig

	arbitrationExecuted bool
	arbitrationsUsed    int
	pendingFreshQC      bool

	consecutivePedanticQCRounds int
	qcCircuitBroken             bool
	qcReprosSnapshot            *blob.ObjectMeta
}

// NewQCLedger constructs a QCLedger initialized with valid qc.criteria keys.
func NewQCLedger(criteria map[string]string) (*QCLedger, error) {
	if len(criteria) == 0 {
		return nil, fmt.Errorf("qc criteria must not be empty")
	}
	copied := make(map[string]string, len(criteria))
	for k, v := range criteria {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("qc criteria keys and descriptions must not be empty")
		}
		copied[k] = v
	}
	return &QCLedger{
		criteria: copied,
		nextSeq:  1,
		byID:     make(map[string]int),
	}, nil
}

// Criteria returns a defensive copy of the configured criteria map.
func (l *QCLedger) Criteria() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.criteria)
}

// SetCurrentRound records the QC round assigned to issues opened after this call.
func (l *QCLedger) SetCurrentRound(round int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.currentRound = round
}

// CurrentRound returns the QC round most recently assigned to newly opened issues.
func (l *QCLedger) CurrentRound() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.currentRound
}

// PriorAuditRounds returns the cumulative count of QC audit rounds completed in earlier
// epochs before a resume budget reset.
func (l *QCLedger) PriorAuditRounds() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.priorAuditRounds
}

// ResetRoundForNewEpoch resets the per-epoch currentRound counter to 0 while folding any
// completed rounds into priorAuditRounds and preserving lastAuditedSHA and existing issues.
func (l *QCLedger) ResetRoundForNewEpoch() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.currentRound > 0 {
		l.priorAuditRounds += l.currentRound
	}
	l.currentRound = 0
}

func (l *QCLedger) effectiveOpenedRoundLocked() int {
	if l.currentRound <= 0 {
		return l.currentRound
	}
	return l.priorAuditRounds + l.currentRound
}

// EffectiveRound returns the cumulative audit round (priorAuditRounds + currentRound).
func (l *QCLedger) EffectiveRound() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.effectiveOpenedRoundLocked()
}

// FreezeBaselineRound returns the persisted baseline round used to compute relative rounds.
func (l *QCLedger) FreezeBaselineRound() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.freezeBaselineRound
}

// RelativeEffectiveRound returns max(1, effectiveRound - FreezeBaselineRound).
func (l *QCLedger) RelativeEffectiveRound(effectiveRound int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.relativeEffectiveRoundLocked(effectiveRound)
}

func (l *QCLedger) relativeEffectiveRoundLocked(effectiveRound int) int {
	rel := effectiveRound - l.freezeBaselineRound
	if rel < 1 {
		return 1
	}
	return rel
}

// AdvanceFreezeBaselineForScopeExpansion shifts FreezeBaselineRound to max(0, currentEffectiveRound-1)
// so newly granted writable_paths receive an incremental review window starting at relRound = 2.
func (l *QCLedger) AdvanceFreezeBaselineForScopeExpansion(currentEffectiveRound int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if currentEffectiveRound <= 1 {
		l.freezeBaselineRound = 0
		return
	}
	l.freezeBaselineRound = currentEffectiveRound - 1
}

// ResetFreezeBaselineForFreshQC sets FreezeBaselineRound to max(0, currentEffectiveRound-1)
// so a post-arbitration stateless fresh QC round starts at relRound = 1.
func (l *QCLedger) ResetFreezeBaselineForFreshQC(currentEffectiveRound int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if currentEffectiveRound <= 1 {
		l.freezeBaselineRound = 0
		return
	}
	l.freezeBaselineRound = currentEffectiveRound - 1
}

// LastGrantedWritablePathsCount returns the last observed count of operator-granted writable paths.
func (l *QCLedger) LastGrantedWritablePathsCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastGrantedWritablePathsCount
}

// SetLastGrantedWritablePathsCount records the observed count of operator-granted writable paths.
func (l *QCLedger) SetLastGrantedWritablePathsCount(count int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if count < 0 {
		count = 0
	}
	l.lastGrantedWritablePathsCount = count
}

// SetRoundGate installs the per-round convergence policy and delta diff spans for host-side gating.
func (l *QCLedger) SetRoundGate(cfg QCRoundGateConfig) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roundGate = cfg
}

// ClearRoundGate disables per-round convergence gating on this ledger.
func (l *QCLedger) ClearRoundGate() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roundGate = QCRoundGateConfig{}
}

// CanUpdateIssueHint reports whether sofa_qc_update_issue_hint is permitted in the current round.
// Rule A: returns false in frozen rounds (relRound > F).
func (l *QCLedger) CanUpdateIssueHint() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.roundGate.Enforce {
		return true
	}
	relRound := l.relativeEffectiveRoundLocked(l.effectiveOpenedRoundLocked())
	return !l.roundGate.Policy.IsFrozenRelRound(relRound)
}

// HasNewBlockerOrHintUpdateInRound reports whether any blocker was opened OR any repair_hint
// update occurred in effectiveRound.
// HasNewBlockerOrHintUpdateInRound reports whether any blocker was opened OR any repair_hint
// update occurred in effectiveRound. lastHintUpdateEffectiveRound is authoritative across epochs;
// NegotiationHistory entries store per-epoch rounds and are only consulted when priorAuditRounds == 0
// (legacy snapshots saved before lastHintUpdateEffectiveRound existed).
func (l *QCLedger) HasNewBlockerOrHintUpdateInRound(effectiveRound int) bool {
	if effectiveRound <= 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastHintUpdateEffectiveRound == effectiveRound {
		return true
	}
	for _, issue := range l.history {
		if issue.OpenedRound == effectiveRound && issueSeverity(issue) == QCSeverityBlocker {
			return true
		}
		if l.priorAuditRounds == 0 {
			for _, entry := range issue.NegotiationHistory {
				if entry.Action == "update_hint" && entry.Round == effectiveRound {
					return true
				}
			}
		}
	}
	return false
}

// LastAuditedSHA returns the commit SHA audited in the most recent completed QC round.
func (l *QCLedger) LastAuditedSHA() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastAuditedSHA
}

// SetLastAuditedSHA records the commit SHA audited by the latest completed QC round so
// Round 2+ can scope incremental regression review to git diff <prev_round_sha>..HEAD.
func (l *QCLedger) SetLastAuditedSHA(sha string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lastAuditedSHA = strings.TrimSpace(sha)
}

type openRoundGateState struct {
	effectiveRound        int
	relRound              int
	enforced              bool
	frozen                bool
	quotaLimit            int
	quotaLimited          bool
	existingRoundBlockers int
	batchAcceptedBlockers int
	roots                 PathScopeRoots
}

type resolvedOpenIssue struct {
	severity             string
	autoDowngradedReason string
	anchorLine           int
}

func (l *QCLedger) newOpenRoundGateStateLocked() openRoundGateState {
	effectiveRound := l.effectiveOpenedRoundLocked()
	relRound := l.relativeEffectiveRoundLocked(effectiveRound)
	gs := openRoundGateState{
		effectiveRound: effectiveRound,
		relRound:       relRound,
		enforced:       l.roundGate.Enforce,
		roots: PathScopeRoots{
			WorkspaceRoot: l.roundGate.WorkspaceRoot,
			ArtifactsRoot: l.roundGate.ArtifactsRoot,
		},
	}
	if !gs.enforced {
		return gs
	}
	gs.frozen = l.roundGate.Policy.IsFrozenRelRound(relRound)
	gs.quotaLimit, gs.quotaLimited = l.roundGate.Policy.QuotaForRelRound(relRound)
	if gs.quotaLimited {
		for _, issue := range l.history {
			if issue.OpenedRound == effectiveRound && issueSeverity(issue) == QCSeverityBlocker {
				gs.existingRoundBlockers++
			}
		}
	}
	return gs
}

func (l *QCLedger) resolveAndValidateOpenIssueLocked(i int, in QCIssueInput, gs *openRoundGateState) (resolvedOpenIssue, error) {
	if _, ok := l.criteria[in.Criterion]; !ok {
		return resolvedOpenIssue{}, fmt.Errorf("issues[%d]: unknown criterion %q (allowed: %s)", i, in.Criterion, strings.Join(l.sortedCriteriaKeysLocked(), ", "))
	}
	severity, err := normalizeQCSeverity(in.Severity)
	if err != nil {
		return resolvedOpenIssue{}, fmt.Errorf("issues[%d]: %w", i, err)
	}
	anchorLine := resolveIssueAnchorLine(in)
	in.AnchorLine = anchorLine
	var downgradeReason string
	if gs.enforced && severity == QCSeverityBlocker {
		switch {
		case gs.frozen:
			severity = QCSeverityNit
			downgradeReason = AutoDowngradeReasonFrozenRound
		case gs.relRound >= 2 && l.roundGate.DeltaSpans != nil && !blockerWithinDeltaLocked(in, gs.roots, l.roundGate.DeltaSpans):
			severity = QCSeverityNit
			downgradeReason = AutoDowngradeReasonOutsideDeltaDiff
		case gs.quotaLimited && gs.existingRoundBlockers+gs.batchAcceptedBlockers >= gs.quotaLimit:
			severity = QCSeverityNit
			downgradeReason = AutoDowngradeReasonRoundQuotaExceeded
		default:
			gs.batchAcceptedBlockers++
		}
	}
	if err := validateOpenIssueFields(i, severity, in); err != nil {
		return resolvedOpenIssue{}, err
	}
	return resolvedOpenIssue{severity: severity, autoDowngradedReason: downgradeReason, anchorLine: anchorLine}, nil
}

func validateOpenIssueFields(i int, severity string, in QCIssueInput) error {
	if severity == QCSeverityBlocker && strings.TrimSpace(in.RealisticTrigger) == "" {
		return fmt.Errorf("issues[%d]: realistic_trigger is required when severity is %q: describe the realistic production/caller path that triggers the defect, or use severity %q or %q for a non-blocking observation", i, QCSeverityBlocker, QCSeverityNit, QCSeveritySuggestion)
	}
	if err := validateQCIssueReproSnippet(i, severity, in.ReproSnippet); err != nil {
		return err
	}
	if err := validateQCIssueRepairHint(i, severity, in.RepairHint); err != nil {
		return err
	}
	if _, err := ValidateQCReproFileLexical(in.ReproFile); err != nil {
		return fmt.Errorf("issues[%d]: %w", i, err)
	}
	if strings.TrimSpace(in.Code) == "" {
		return fmt.Errorf("issues[%d]: code is required", i)
	}
	if strings.TrimSpace(in.Message) == "" {
		return fmt.Errorf("issues[%d]: message is required", i)
	}
	return nil
}

// OpenIssues validates all inputs atomically, assigns sequential QC-001.. IDs, and records them.
// When a round gate is active, Rules B/C/D silently downgrade disallowed blockers to nit with
// AutoDowngradedReason set, skipping blocker-only validation for those entries.
func (l *QCLedger) OpenIssues(inputs []QCIssueInput) ([]QCIssue, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("at least one issue is required")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	if len(l.criteria) == 0 {
		return nil, fmt.Errorf("qc ledger has no configured criteria")
	}

	gs := l.newOpenRoundGateStateLocked()
	resolved := make([]resolvedOpenIssue, len(inputs))
	for i, in := range inputs {
		res, err := l.resolveAndValidateOpenIssueLocked(i, in, &gs)
		if err != nil {
			return nil, err
		}
		resolved[i] = res
	}

	opened := make([]QCIssue, 0, len(inputs))
	for i, in := range inputs {
		id := fmt.Sprintf("QC-%03d", l.nextSeq)
		l.nextSeq++
		issue := QCIssue{
			ID:                   id,
			Criterion:            in.Criterion,
			Code:                 strings.TrimSpace(in.Code),
			Message:              strings.TrimSpace(in.Message),
			Path:                 strings.TrimSpace(in.Path),
			AnchorLine:           resolved[i].anchorLine,
			CanonicalPath:        strings.TrimSpace(in.CanonicalPath),
			Evidence:             strings.TrimSpace(in.Evidence),
			RepairHint:           strings.TrimSpace(in.RepairHint),
			Severity:             resolved[i].severity,
			AutoDowngradedReason: resolved[i].autoDowngradedReason,
			RealisticTrigger:     strings.TrimSpace(in.RealisticTrigger),
			ReproSnippet:         strings.TrimSpace(in.ReproSnippet),
			ReproFile:            strings.TrimSpace(in.ReproFile),
			OpenedRound:          gs.effectiveRound,
		}
		l.byID[id] = len(l.history)
		l.history = append(l.history, issue)
		l.openIDs = append(l.openIDs, id)
		opened = append(opened, issue)
	}
	return opened, nil
}

var qcPathTrailingLineRE = regexp.MustCompile(`:(\d+)(?::\d+)?(?:-\d+)?$`)

func resolveIssueAnchorLine(in QCIssueInput) int {
	if in.AnchorLine > 0 {
		return in.AnchorLine
	}
	trimmed := strings.TrimSpace(in.Path)
	if trimmed == "" {
		return in.AnchorLine
	}
	m := qcPathTrailingLineRE.FindStringSubmatch(trimmed)
	if len(m) < 2 {
		return in.AnchorLine
	}
	line, err := strconv.Atoi(m[1])
	if err != nil || line <= 0 {
		return in.AnchorLine
	}
	return line
}

func blockerWithinDeltaLocked(in QCIssueInput, roots PathScopeRoots, delta DeltaLineSet) bool {
	if delta == nil {
		return false
	}
	rawPath := TrimPathLineSuffix(in.Path)
	if rawPath == "" {
		return false
	}
	relPath, artifact, ok := ResolveQCPathScope(rawPath, roots)
	if !ok {
		return false
	}
	if artifact {
		return true
	}
	anchorLine := resolveIssueAnchorLine(in)
	if anchorLine <= 0 || relPath == "" {
		return false
	}
	return delta.Contains(relPath, anchorLine)
}

// UpdateIssueHint replaces the actionable repair_hint on an unresolved blocker and records
// an audit entry. QC uses it in Round 2+ to publish the per-issue residual gap the Worker
// must close next round.
func (l *QCLedger) UpdateIssueHint(id, repairHint string) (QCIssue, error) {
	return l.UpdateIssueHintWithReproFile(id, repairHint, "")
}

// UpdateIssueHintWithReproFile replaces the actionable repair_hint on an unresolved blocker
// and, when reproFile is non-empty, attaches its repro_file path atomically. Once a non-empty
// repro_file is recorded on an issue, it is locked and cannot be replaced with a different file.
func (l *QCLedger) UpdateIssueHintWithReproFile(id, repairHint, reproFile string) (QCIssue, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return QCIssue{}, fmt.Errorf("issue id must not be empty")
	}
	hint := strings.TrimSpace(repairHint)
	if len(hint) > qcRepairHintMaxBytes {
		return QCIssue{}, fmt.Errorf("repair_hint must be at most %d bytes (got %d): state (a) the verifiable closure condition, (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block with concrete regression test case(s)", qcRepairHintMaxBytes, len(hint))
	}
	if hint == "" || isPlaceholderRepairHint(hint) {
		return QCIssue{}, fmt.Errorf("repair_hint is required and must not be a placeholder: state (a) the verifiable closure condition (what behavior/invariant closes the issue), (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block with concrete regression test case(s)")
	}
	normalizedRepro, err := ValidateQCReproFileLexical(reproFile)
	if err != nil {
		return QCIssue{}, err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	// Rule A: frozen verification rounds are read-only for repair_hint updates.
	if l.roundGate.Enforce {
		relRound := l.relativeEffectiveRoundLocked(l.effectiveOpenedRoundLocked())
		if l.roundGate.Policy.IsFrozenRelRound(relRound) {
			return QCIssue{}, fmt.Errorf("cannot update repair_hint on issue %q during a frozen verification round (ledger is read-only for blocker hints)", id)
		}
	}

	idx, ok := l.byID[id]
	if !ok {
		return QCIssue{}, fmt.Errorf("unknown issue id %q", id)
	}
	if l.history[idx].Resolved {
		return QCIssue{}, fmt.Errorf("cannot update repair_hint on resolved issue %q", id)
	}
	if issueSeverity(l.history[idx]) != QCSeverityBlocker {
		return QCIssue{}, fmt.Errorf("issue %q is not an open blocker", id)
	}
	existingRepro := strings.TrimSpace(l.history[idx].ReproFile)
	if normalizedRepro != "" && existingRepro != "" && normalizedRepro != existingRepro {
		return QCIssue{}, fmt.Errorf(
			"cannot replace locked repro_file %q on issue %q with %q: the original repro_file is locked to prevent goalpost-moving; if the original repro now passes, call %s on %q and open a new issue_id via %s for any new failure",
			existingRepro, id, normalizedRepro, ToolSofaQCResolveIssues, id, ToolSofaQCOpenIssues,
		)
	}
	l.history[idx].RepairHint = hint
	l.history[idx].HintUpdateCount++
	if normalizedRepro != "" && existingRepro == "" {
		l.history[idx].ReproFile = normalizedRepro
	}
	effectiveRound := l.effectiveOpenedRoundLocked()
	l.lastHintUpdateEffectiveRound = effectiveRound
	l.history[idx].NegotiationHistory = append(l.history[idx].NegotiationHistory, QCNegotiationEntry{
		Round:     l.currentRound,
		Actor:     "qc",
		Action:    "update_hint",
		Rationale: hint,
	})
	return cloneQCIssue(l.history[idx]), nil
}

// ResolveIssues validates all issue IDs atomically and marks them resolved with evidence.
func (l *QCLedger) ResolveIssues(ids []string, resolutionEvidence string) ([]QCIssue, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("at least one issue id is required")
	}
	evidence := strings.TrimSpace(resolutionEvidence)
	if evidence == "" {
		return nil, fmt.Errorf("resolution_evidence is required")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	seen := make(map[string]struct{}, len(ids))
	indices := make([]int, 0, len(ids))
	for i, rawID := range ids {
		id := strings.TrimSpace(rawID)
		if id == "" {
			return nil, fmt.Errorf("ids[%d]: issue id must not be empty", i)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("duplicate issue id %q in resolve request", id)
		}
		seen[id] = struct{}{}

		idx, exists := l.byID[id]
		if !exists {
			return nil, fmt.Errorf("unknown issue id %q", id)
		}
		if l.history[idx].Resolved {
			return nil, fmt.Errorf("issue %q is already resolved", id)
		}
		indices = append(indices, idx)
	}

	resolved := make([]QCIssue, 0, len(indices))
	for _, idx := range indices {
		l.history[idx].Resolved = true
		l.history[idx].ResolvedRound = l.currentRound
		l.history[idx].ResolutionEvidence = evidence
		resolved = append(resolved, cloneQCIssue(l.history[idx]))
	}

	remaining := make([]string, 0, len(l.openIDs))
	for _, openID := range l.openIDs {
		if _, wasResolved := seen[openID]; !wasResolved {
			remaining = append(remaining, openID)
		}
	}
	l.openIDs = remaining
	return resolved, nil
}

// MarkArbitrationExecuted records that duo-review arbitration already ran for this node and
// whether the next QC session must be a stateless fresh one. It is the backward-compatible marker
// for resuming an already-run arbitration and counts as one used arbitration when no counter has
// been recorded yet.
func (l *QCLedger) MarkArbitrationExecuted(pendingFreshQC bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()
	l.arbitrationExecuted = true
	if l.arbitrationsUsed == 0 {
		l.arbitrationsUsed = 1
	}
	l.pendingFreshQC = pendingFreshQC
}

// RecordArbitrationRun records one completed duo-review arbitration and whether the next QC
// session must be a stateless fresh one. It increments the persisted arbitration budget counter.
func (l *QCLedger) RecordArbitrationRun(pendingFreshQC bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()
	l.arbitrationExecuted = true
	l.arbitrationsUsed++
	l.pendingFreshQC = pendingFreshQC
}

// ArbitrationExecuted reports whether duo-review arbitration already ran.
func (l *QCLedger) ArbitrationExecuted() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()
	return l.arbitrationExecuted
}

// ArbitrationsUsed reports how many duo-review arbitrations have completed for this node.
func (l *QCLedger) ArbitrationsUsed() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()
	return l.arbitrationsUsed
}

// PendingFreshQC reports whether the next QC session must be a stateless fresh one.
func (l *QCLedger) PendingFreshQC() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()
	return l.pendingFreshQC
}

// SupersedeAllOpenIssues archives every open issue as resolved by arbitration, records the
// resolution evidence, clears the pending-fresh-QC marker, and returns the archived count.
func (l *QCLedger) SupersedeAllOpenIssues(reason string, round int) int {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = QCSupersededByArbitrationReason
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	superseded := 0
	for _, id := range l.openIDs {
		idx, ok := l.byID[id]
		if !ok {
			continue
		}
		l.history[idx].Resolved = true
		if round > 0 {
			l.history[idx].ResolvedRound = round
		}
		l.history[idx].ResolutionEvidence = reason
		if round > 0 {
			l.history[idx].NegotiationHistory = append(l.history[idx].NegotiationHistory, QCNegotiationEntry{
				Round:     round,
				Actor:     "arbitrator",
				Action:    "supersede",
				Rationale: reason,
			})
		}
		superseded++
	}
	l.openIDs = nil
	l.pendingFreshQC = false
	return superseded
}

// SubmitVerdict enforces cross-round pass/revise ledger invariants before accepting a verdict.
func (l *QCLedger) SubmitVerdict(decision, summary string) (QCVerdict, error) {
	trimmedSummary := strings.TrimSpace(summary)
	if trimmedSummary == "" {
		return QCVerdict{}, fmt.Errorf("verdict summary is required")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	switch decision {
	case "pass":
		blockerIDs := l.openBlockerIDsLocked()
		if len(blockerIDs) > 0 {
			return QCVerdict{}, fmt.Errorf("cannot submit pass verdict while %d open blocker issues remain (%s); verify and resolve them via sofa_qc_resolve_issues first", len(blockerIDs), strings.Join(blockerIDs, ", "))
		}
	case "revise":
		if len(l.openBlockerIDsLocked()) == 0 {
			return QCVerdict{}, fmt.Errorf("cannot submit revise verdict with 0 open blocker issues; record at least one blocker via sofa_qc_open_issues first")
		}
	default:
		return QCVerdict{}, fmt.Errorf("decision must be \"pass\" or \"revise\", got %q", decision)
	}

	return QCVerdict{
		Decision: decision,
		Summary:  trimmedSummary,
	}, nil
}

// OpenIssuesSnapshot returns a copy of currently open QC issues in open order.
func (l *QCLedger) OpenIssuesSnapshot() []QCIssue {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	out := make([]QCIssue, 0, len(l.openIDs))
	for _, id := range l.openIDs {
		if idx, ok := l.byID[id]; ok {
			out = append(out, cloneQCIssue(l.history[idx]))
		}
	}
	return out
}

// OpenBlockerIssuesSnapshot returns a copy of currently open blocker issues in open order.
func (l *QCLedger) OpenBlockerIssuesSnapshot() []QCIssue {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	out := make([]QCIssue, 0, len(l.openIDs))
	for _, id := range l.openIDs {
		idx, ok := l.byID[id]
		if !ok {
			continue
		}
		issue := l.history[idx]
		if issueSeverity(issue) == QCSeverityBlocker {
			out = append(out, cloneQCIssue(issue))
		}
	}
	return out
}

// AllIssues returns a defensive copy of all opened issues (both open and resolved).
func (l *QCLedger) AllIssues() []QCIssue {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()
	return cloneQCIssues(l.history)
}

// DowngradeIssue turns an unresolved blocker into a suggestion and records the QC rationale.
func (l *QCLedger) DowngradeIssue(id, rationale string) (QCIssue, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return QCIssue{}, fmt.Errorf("issue id must not be empty")
	}
	rationale = strings.TrimSpace(rationale)
	if rationale == "" {
		return QCIssue{}, fmt.Errorf("downgrade rationale is required")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	idx, ok := l.byID[id]
	if !ok {
		return QCIssue{}, fmt.Errorf("unknown issue id %q", id)
	}
	if l.history[idx].Resolved {
		return QCIssue{}, fmt.Errorf("cannot downgrade resolved issue %q", id)
	}
	if issueSeverity(l.history[idx]) != QCSeverityBlocker {
		return QCIssue{}, fmt.Errorf("issue %q is not an open blocker", id)
	}

	l.history[idx].Severity = QCSeveritySuggestion
	l.history[idx].NegotiationHistory = append(l.history[idx].NegotiationHistory, QCNegotiationEntry{
		Round:     l.currentRound,
		Actor:     "qc",
		Action:    "downgrade",
		Rationale: rationale,
	})
	return cloneQCIssue(l.history[idx]), nil
}

// DowngradeIssueToNit turns an unresolved blocker into an open nit and records the triage audit.
func (l *QCLedger) DowngradeIssueToNit(id, actor, rationale string) error {
	id = strings.TrimSpace(id)
	actor = strings.TrimSpace(actor)
	rationale = strings.TrimSpace(rationale)
	if id == "" {
		return fmt.Errorf("issue id must not be empty")
	}
	if actor == "" {
		return fmt.Errorf("downgrade actor is required")
	}
	if rationale == "" {
		return fmt.Errorf("downgrade rationale is required")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	idx, ok := l.byID[id]
	if !ok {
		return fmt.Errorf("unknown issue id %q", id)
	}
	if l.history[idx].Resolved {
		return fmt.Errorf("cannot downgrade resolved issue %q", id)
	}
	if issueSeverity(l.history[idx]) != QCSeverityBlocker {
		return fmt.Errorf("issue %q is not an open blocker", id)
	}

	l.history[idx].Severity = QCSeverityNit
	l.history[idx].NegotiationHistory = append(l.history[idx].NegotiationHistory, QCNegotiationEntry{
		Round:     l.currentRound,
		Actor:     actor,
		Action:    "downgrade_to_nit",
		Rationale: rationale,
	})
	return nil
}

// AppendNegotiation atomically appends one audit entry to an existing issue.
func (l *QCLedger) AppendNegotiation(id string, entry QCNegotiationEntry) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("issue id must not be empty")
	}
	entry.Actor = strings.TrimSpace(entry.Actor)
	entry.Action = strings.TrimSpace(entry.Action)
	entry.Rationale = strings.TrimSpace(entry.Rationale)
	if entry.Round <= 0 {
		return fmt.Errorf("negotiation round must be positive")
	}
	if entry.Actor == "" {
		return fmt.Errorf("negotiation actor is required")
	}
	if entry.Action == "" {
		return fmt.Errorf("negotiation action is required")
	}
	if entry.Rationale == "" {
		return fmt.Errorf("negotiation rationale is required")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()
	idx, ok := l.byID[id]
	if !ok {
		return fmt.Errorf("unknown issue id %q", id)
	}
	l.history[idx].NegotiationHistory = append(l.history[idx].NegotiationHistory, entry)
	return nil
}

// FormatHistoryForPrompt renders a deterministic Markdown review ledger for model prompts.
func (l *QCLedger) FormatHistoryForPrompt() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	issues := cloneQCIssues(l.history)
	slices.SortFunc(issues, func(a, b QCIssue) int {
		return compareQCIssueIDs(a.ID, b.ID)
	})

	var b strings.Builder
	b.WriteString("## QC Review Ledger\n")
	if len(issues) == 0 {
		b.WriteString("\nNo QC issues have been recorded.\n")
		return strings.TrimSpace(b.String())
	}
	for _, issue := range issues {
		status := "OPEN"
		if issue.Resolved {
			status = "RESOLVED"
		}
		severity := strings.ToUpper(issueSeverity(issue))
		fmt.Fprintf(&b, "\n### %s [%s] [%s]\n", issue.ID, severity, status)
		fmt.Fprintf(&b, "- Opened round: %d\n", issue.OpenedRound)
		fmt.Fprintf(&b, "- Criterion: %s\n", issue.Criterion)
		fmt.Fprintf(&b, "- Code: %s\n", issue.Code)
		fmt.Fprintf(&b, "- Message: %s\n", issue.Message)
		if issue.Path != "" {
			fmt.Fprintf(&b, "- Path: %s\n", issue.Path)
		}
		if issue.Evidence != "" {
			fmt.Fprintf(&b, "- Evidence: %s\n", issue.Evidence)
		}
		if issue.RealisticTrigger != "" {
			fmt.Fprintf(&b, "- Realistic trigger: %s\n", issue.RealisticTrigger)
		}
		if issue.ReproFile != "" {
			fmt.Fprintf(&b, "- Repro file: %s\n", issue.ReproFile)
		}
		if issue.RepairHint != "" {
			fmt.Fprintf(&b, "- Repair hint: %s\n", issue.RepairHint)
		}
		if issue.ResolutionEvidence != "" {
			fmt.Fprintf(&b, "- Resolution evidence: %s\n", issue.ResolutionEvidence)
		}
		if len(issue.NegotiationHistory) == 0 {
			b.WriteString("- Negotiation history: none\n")
			continue
		}
		b.WriteString("- Negotiation history:\n")
		for _, entry := range issue.NegotiationHistory {
			fmt.Fprintf(&b, "  - round %d %s %s: %s\n", entry.Round, entry.Actor, entry.Action, entry.Rationale)
		}
	}
	return strings.TrimSpace(b.String())
}

// Snapshot serializes QCLedger state to JSON for checkpointing across rounds.
func (l *QCLedger) Snapshot() ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInit()

	snap := qcLedgerSnapshot{
		Criteria:                      maps.Clone(l.criteria),
		CurrentRound:                  l.currentRound,
		PriorAuditRounds:              l.priorAuditRounds,
		FreezeBaselineRound:           l.freezeBaselineRound,
		LastGrantedWritablePathsCount: l.lastGrantedWritablePathsCount,
		LastHintUpdateEffectiveRound:  l.lastHintUpdateEffectiveRound,
		LastAuditedSHA:                l.lastAuditedSHA,
		NextSeq:                       l.nextSeq,
		History:                       cloneQCIssues(l.history),
		ArbitrationExecuted:           l.arbitrationExecuted,
		ArbitrationsUsed:              l.arbitrationsUsed,
		PendingFreshQC:                l.pendingFreshQC,
		ConsecutivePedanticRounds:     l.consecutivePedanticQCRounds,
		QCCircuitBroken:               l.qcCircuitBroken,
		QCReprosSnapshot:              cloneBlobObjectMeta(l.qcReprosSnapshot),
	}
	return json.Marshal(snap)
}

// Restore replaces QCLedger state from a serialized Snapshot.
func (l *QCLedger) Restore(data []byte) error {
	var snap qcLedgerSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("unmarshal qc ledger snapshot: %w", err)
	}
	if len(snap.Criteria) == 0 {
		return fmt.Errorf("qc ledger snapshot missing criteria")
	}
	for k, v := range snap.Criteria {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return fmt.Errorf("qc ledger snapshot has invalid criteria entry")
		}
	}
	if snap.NextSeq < 1 {
		snap.NextSeq = len(snap.History) + 1
	}
	if snap.ArbitrationsUsed < 0 {
		return fmt.Errorf("qc ledger snapshot has negative arbitrations_used %d", snap.ArbitrationsUsed)
	}
	if snap.ConsecutivePedanticRounds < 0 {
		return fmt.Errorf("qc ledger snapshot has negative consecutive_pedantic_rounds %d", snap.ConsecutivePedanticRounds)
	}
	if snap.PriorAuditRounds < 0 {
		return fmt.Errorf("qc ledger snapshot has negative prior_audit_rounds %d", snap.PriorAuditRounds)
	}
	if snap.FreezeBaselineRound < 0 {
		return fmt.Errorf("qc ledger snapshot has negative freeze_baseline_round %d", snap.FreezeBaselineRound)
	}
	if snap.LastGrantedWritablePathsCount < 0 {
		return fmt.Errorf("qc ledger snapshot has negative last_granted_writable_paths_count %d", snap.LastGrantedWritablePathsCount)
	}
	if snap.ArbitrationsUsed == 0 && snap.ArbitrationExecuted {
		snap.ArbitrationsUsed = 1
	}
	if snap.ArbitrationsUsed > 0 {
		snap.ArbitrationExecuted = true
	}

	normalizedHistory := make([]QCIssue, len(snap.History))
	byID := make(map[string]int, len(snap.History))
	openIDs := make([]string, 0, len(snap.History))
	for i, rawIssue := range snap.History {
		issue, err := sanitizeRestoredIssue(i, rawIssue, byID)
		if err != nil {
			return err
		}
		normalizedHistory[i] = issue
		byID[issue.ID] = i
		if !issue.Resolved {
			openIDs = append(openIDs, issue.ID)
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.criteria = maps.Clone(snap.Criteria)
	l.currentRound = snap.CurrentRound
	l.priorAuditRounds = snap.PriorAuditRounds
	l.freezeBaselineRound = snap.FreezeBaselineRound
	l.lastGrantedWritablePathsCount = snap.LastGrantedWritablePathsCount
	l.lastHintUpdateEffectiveRound = snap.LastHintUpdateEffectiveRound
	l.lastAuditedSHA = strings.TrimSpace(snap.LastAuditedSHA)
	l.nextSeq = snap.NextSeq
	l.history = normalizedHistory
	l.byID = byID
	l.openIDs = openIDs
	l.arbitrationExecuted = snap.ArbitrationExecuted
	l.arbitrationsUsed = snap.ArbitrationsUsed
	l.pendingFreshQC = snap.PendingFreshQC
	l.consecutivePedanticQCRounds = snap.ConsecutivePedanticRounds
	l.qcCircuitBroken = snap.QCCircuitBroken
	l.qcReprosSnapshot = cloneBlobObjectMeta(snap.QCReprosSnapshot)
	return nil
}

func sanitizeRestoredIssue(index int, issue QCIssue, byID map[string]int) (QCIssue, error) {
	if strings.TrimSpace(issue.ID) == "" {
		return QCIssue{}, fmt.Errorf("qc ledger snapshot history[%d] missing id", index)
	}
	if _, dup := byID[issue.ID]; dup {
		return QCIssue{}, fmt.Errorf("qc ledger snapshot has duplicate issue id %q", issue.ID)
	}
	severity, err := normalizeQCSeverity(issue.Severity)
	if err != nil {
		return QCIssue{}, fmt.Errorf("qc ledger snapshot history[%d]: %w", index, err)
	}
	issue.Severity = severity
	if issue.ResolvedRound < 0 {
		return QCIssue{}, fmt.Errorf("qc ledger snapshot history[%d] has negative resolved_round %d", index, issue.ResolvedRound)
	}
	if issue.HintUpdateCount < 0 {
		return QCIssue{}, fmt.Errorf("qc ledger snapshot history[%d] has negative hint_update_count %d", index, issue.HintUpdateCount)
	}
	// Legacy snapshots persisted before resolved_round existed carry Resolved=true with
	// ResolvedRound==0; they are left intact and interpreted explicitly by round-aware
	// prompt reconstruction as resolved for every round.
	if issue.ResolvedRound > 0 && !issue.Resolved {
		issue.Resolved = true
	}
	if issue.ReproFile != "" {
		cleanRepro, reproErr := ValidateQCReproFileLexical(issue.ReproFile)
		if reproErr != nil {
			// Defense-in-depth: strip tampered/invalid repro_file paths from persisted snapshots.
			issue.ReproFile = ""
		} else {
			issue.ReproFile = cleanRepro
		}
	}
	issue.NegotiationHistory = slices.Clone(issue.NegotiationHistory)
	return issue, nil
}

// QCReprosSnapshot returns a defensive copy of the latest persisted qc-repros BlobStore snapshot
// metadata recorded on this ledger, or nil if none has been captured.
func (l *QCLedger) QCReprosSnapshot() *blob.ObjectMeta {
	l.mu.Lock()
	defer l.mu.Unlock()
	return cloneBlobObjectMeta(l.qcReprosSnapshot)
}

// SetQCReprosSnapshot records the latest qc-repros BlobStore snapshot metadata on this ledger so
// cross-epoch restarts restore /.sofa/qc-repros even if no Work checkpoint happened after QC.
func (l *QCLedger) SetQCReprosSnapshot(meta *blob.ObjectMeta) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.qcReprosSnapshot = cloneBlobObjectMeta(meta)
}

func cloneBlobObjectMeta(meta *blob.ObjectMeta) *blob.ObjectMeta {
	if meta == nil {
		return nil
	}
	cp := *meta
	return &cp
}

// PedanticCircuitState returns the persisted consecutive all-pedantic triage round count
// and whether the QC circuit breaker has tripped for this node execution.
func (l *QCLedger) PedanticCircuitState() (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.consecutivePedanticQCRounds, l.qcCircuitBroken
}

// SetPedanticCircuitState records the circuit-breaker tracking state so checkpoint resume
// keeps skipping QC after the threshold was reached.
func (l *QCLedger) SetPedanticCircuitState(consecutiveRounds int, broken bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if consecutiveRounds < 0 {
		consecutiveRounds = 0
	}
	l.consecutivePedanticQCRounds = consecutiveRounds
	l.qcCircuitBroken = broken
}

// PedanticCircuitStateFromSnapshot extracts the consecutive all-pedantic round streak and
// circuit-breaker flag from a persisted QC ledger snapshot. An empty snapshot yields the zero
// state; a malformed snapshot or negative streak is reported as an error.
func PedanticCircuitStateFromSnapshot(data []byte) (int, bool, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return 0, false, nil
	}
	var snap struct {
		ConsecutivePedanticRounds int  `json:"consecutive_pedantic_rounds,omitempty"`
		QCCircuitBroken           bool `json:"qc_circuit_broken,omitempty"`
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		return 0, false, fmt.Errorf("unmarshal qc ledger snapshot circuit state: %w", err)
	}
	if snap.ConsecutivePedanticRounds < 0 {
		return 0, false, fmt.Errorf("qc ledger snapshot has negative consecutive_pedantic_rounds %d", snap.ConsecutivePedanticRounds)
	}
	return snap.ConsecutivePedanticRounds, snap.QCCircuitBroken, nil
}

// ClearQCLedgerArbitrationState validates a persisted snapshot with Restore and returns the same
// ledger with only the arbitration flags and budget counter reset. Issue history and next_seq are
// preserved, so a same-base rework keeps prior blockers and the monotonic QC-### sequence intact.
// The raw bytes are never mutated; callers keep the original snapshot when validation fails.
func ClearQCLedgerArbitrationState(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var ledger QCLedger
	if err := ledger.Restore(raw); err != nil {
		return nil, err
	}
	var snap qcLedgerSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("unmarshal qc ledger snapshot: %w", err)
	}
	snap.ArbitrationExecuted = false
	snap.ArbitrationsUsed = 0
	snap.PendingFreshQC = false
	cleared, err := json.Marshal(snap)
	if err != nil {
		return nil, fmt.Errorf("marshal qc ledger snapshot: %w", err)
	}
	return cleared, nil
}

// QCLedgerSnapshotCurrentRound extracts the persisted current QC round from a checkpoint's
// QC ledger snapshot. It returns (0, false) for an empty or malformed snapshot.
func QCLedgerSnapshotCurrentRound(data []byte) (int, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return 0, false
	}
	var snap qcLedgerSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return 0, false
	}
	if snap.CurrentRound < 0 {
		return 0, false
	}
	return snap.CurrentRound, true
}

func (l *QCLedger) ensureInit() {
	if l.byID == nil {
		l.byID = make(map[string]int)
	}
	if l.nextSeq < 1 {
		l.nextSeq = 1
	}
}

func (l *QCLedger) sortedCriteriaKeysLocked() []string {
	keys := make([]string, 0, len(l.criteria))
	for k := range l.criteria {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (l *QCLedger) openBlockerIDsLocked() []string {
	out := make([]string, 0, len(l.openIDs))
	for _, id := range l.openIDs {
		idx, ok := l.byID[id]
		if ok && issueSeverity(l.history[idx]) == QCSeverityBlocker {
			out = append(out, id)
		}
	}
	return out
}

const (
	qcReproSnippetMaxBytes = 800
	qcReproSnippetMaxLines = 15
	qcRepairHintMaxBytes   = 1000
)

func validateQCIssueRepairHint(index int, severity, raw string) error {
	hint := strings.TrimSpace(raw)
	if hint != "" && len(hint) > qcRepairHintMaxBytes {
		return fmt.Errorf("issues[%d]: repair_hint must be at most %d bytes (got %d): state (a) the verifiable closure condition, (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block with concrete regression test case(s)", index, qcRepairHintMaxBytes, len(hint))
	}
	if severity != QCSeverityBlocker {
		return nil
	}
	if hint == "" || isPlaceholderRepairHint(hint) {
		return fmt.Errorf("issues[%d]: repair_hint is required when severity is %q and must not be a placeholder: state (a) the verifiable closure condition (what behavior/invariant closes the issue), (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block with concrete regression test case(s); or use severity %q or %q for a non-blocking observation", index, QCSeverityBlocker, QCSeverityNit, QCSeveritySuggestion)
	}
	return nil
}

func isPlaceholderRepairHint(hint string) bool {
	normalized := strings.ToLower(strings.TrimSpace(hint))
	normalized = strings.Trim(normalized, " \t\r\n`\"'.,;:-_*<>()")
	switch normalized {
	case "", "n/a", "na", "none", "todo", "tbd", "placeholder", "xxx", "fixme", "unknown",
		"sample", "example", "missing", "fix", "fixed", "fix it", "fix this",
		"see above", "same as above", "as above",
		"not applicable", "not-applicable", "does not apply", "not available",
		"to be determined", "to be decided", "to be determined later", "to be confirmed", "tba", "tbc",
		"pending", "pending determination", "not determined", "not yet determined", "not specified", "unspecified",
		"no repair hint", "no hint", "no remediation", "no remediation hint",
		"no fix", "no fix needed", "no change needed", "no action needed", "no action required",
		"no guidance", "not provided", "none provided", "none given", "none needed", "not needed", "nothing",
		"missing hint", "missing repair hint", "not sure", "will update", "will be updated",
		"needs investigation", "needs more investigation", "unknown at this time":
		return true
	default:
		return false
	}
}

func validateQCIssueReproSnippet(index int, severity, raw string) error {
	snippet := strings.TrimSpace(raw)
	if snippet != "" {
		lines := qcReproSnippetLineCount(snippet)
		if len(snippet) > qcReproSnippetMaxBytes || lines > qcReproSnippetMaxLines {
			return fmt.Errorf("issues[%d]: repro_snippet must be at most %d bytes and %d lines (got %d bytes, %d lines): include only the minimal reproducible code/input snippet", index, qcReproSnippetMaxBytes, qcReproSnippetMaxLines, len(snippet), lines)
		}
	}
	if severity != QCSeverityBlocker {
		return nil
	}
	if snippet == "" || isPlaceholderReproSnippet(snippet) {
		return fmt.Errorf("issues[%d]: repro_snippet is required when severity is %q and must not be a placeholder: include the minimal reproducible code/input snippet, or a 1-line factual evidence string for non-code blockers (for example \"missing POST /api/v1/... handler\"), or use severity %q or %q for a non-blocking observation", index, QCSeverityBlocker, QCSeverityNit, QCSeveritySuggestion)
	}
	return nil
}

func qcReproSnippetLineCount(snippet string) int {
	normalized := strings.ReplaceAll(snippet, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return strings.Count(normalized, "\n") + 1
}

func isPlaceholderReproSnippet(snippet string) bool {
	normalized := strings.ToLower(strings.TrimSpace(snippet))
	normalized = strings.Trim(normalized, " \t\r\n`\"'.,;:-_*<>()")
	switch normalized {
	case "", "n/a", "na", "none", "todo", "tbd", "placeholder", "xxx", "fixme", "unknown", "sample", "example", "missing":
		return true
	default:
		return false
	}
}

func normalizeQCSeverity(severity string) (string, error) {
	switch strings.TrimSpace(severity) {
	case "":
		return QCSeverityBlocker, nil
	case QCSeverityBlocker:
		return QCSeverityBlocker, nil
	case QCSeverityNit:
		return QCSeverityNit, nil
	case QCSeveritySuggestion:
		return QCSeveritySuggestion, nil
	default:
		return "", fmt.Errorf("severity must be %q, %q, or %q, got %q", QCSeverityBlocker, QCSeverityNit, QCSeveritySuggestion, severity)
	}
}

func issueSeverity(issue QCIssue) string {
	severity := strings.TrimSpace(issue.Severity)
	if severity == "" {
		return QCSeverityBlocker
	}
	return severity
}

func cloneQCIssue(issue QCIssue) QCIssue {
	issue.NegotiationHistory = slices.Clone(issue.NegotiationHistory)
	return issue
}

func cloneQCIssues(issues []QCIssue) []QCIssue {
	out := make([]QCIssue, len(issues))
	for i, issue := range issues {
		out[i] = cloneQCIssue(issue)
	}
	return out
}

func compareQCIssueIDs(a, b string) int {
	aSeq, aErr := strconv.Atoi(strings.TrimPrefix(a, "QC-"))
	bSeq, bErr := strconv.Atoi(strings.TrimPrefix(b, "QC-"))
	if aErr == nil && bErr == nil {
		switch {
		case aSeq < bSeq:
			return -1
		case aSeq > bSeq:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(a, b)
}
