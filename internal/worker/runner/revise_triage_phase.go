package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
)

const (
	reviseTriageAuditActor           = "revise_triage"
	defaultReviseTriageTimeout       = 60 * time.Second
	reviseTriageResultReasonMaxBytes = 512
)

// ReviseTriageResultKind is the node log event kind carrying one revise-triage summary.
const ReviseTriageResultKind = "revise_triage_result"

// EventKindReviseTriageResult is a runner-local sentinel kind mapped onto ReviseTriageResultKind.
const EventKindReviseTriageResult = harnessruntime.EventKind(-2)

const (
	reviseTriageActionKeep      = "keep"
	reviseTriageActionDowngrade = "downgrade"
)

// ReviseTriageDecisionSummary is the compact per-issue outcome recorded in the triage log event.
type ReviseTriageDecisionSummary struct {
	IssueID string `json:"issue_id"`
	Action  string `json:"action"`
	Reason  string `json:"reason"`
}

// ReviseTriageResultSummary is the structured JSON payload emitted on every triage run or skip.
type ReviseTriageResultSummary struct {
	Round           int                           `json:"round"`
	EvaluatedCount  int                           `json:"evaluated_count"`
	DowngradedCount int                           `json:"downgraded_count"`
	UpheldCount     int                           `json:"upheld_count"`
	AllPedantic     bool                          `json:"all_pedantic"`
	DurationMs      int64                         `json:"duration_ms"`
	Decisions       []ReviseTriageDecisionSummary `json:"decisions"`
	Skipped         bool                          `json:"skipped,omitempty"`
	SkipReason      string                        `json:"skip_reason,omitempty"`
}

// ParseReviseTriageResult decodes a revise_triage_result log text payload.
func ParseReviseTriageResult(text string) (ReviseTriageResultSummary, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ReviseTriageResultSummary{}, false
	}
	var out ReviseTriageResultSummary
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return ReviseTriageResultSummary{}, false
	}
	if out.Round <= 0 && !out.Skipped {
		return ReviseTriageResultSummary{}, false
	}
	return out, true
}

func formatGatekeeperPassSummary(results []GatekeeperRunResult) string {
	if len(results) == 0 {
		return ""
	}
	var b strings.Builder
	for _, result := range results {
		name := strings.TrimSpace(result.Name)
		if name == "" {
			name = "gatekeeper"
		}
		fmt.Fprintf(&b, "### %s (exit %d)\n\n", name, result.ExitCode)
		if tail := strings.TrimSpace(result.OutputTail); tail != "" {
			b.WriteString("```text\n")
			b.WriteString(tail)
			if !strings.HasSuffix(tail, "\n") {
				b.WriteString("\n")
			}
			b.WriteString("```\n\n")
		}
	}
	return strings.TrimSpace(b.String())
}

var errReviseTriageInvalidAssessment = errors.New("revise triage: invalid batch assessment")

type reviseTriageGateResult struct {
	emitted     bool
	allPedantic bool
}

func isReviseQCDecision(decision string) bool {
	return strings.EqualFold(strings.TrimSpace(decision), "revise")
}

// maybeRunReviseTriageGate decides whether a QC round reopens revise-triage. On Round 2+
// a changed normalized verdict rationale reopens triage even when no new blocker or hint
// update occurred, so goalpost-moving on reused blocker IDs can be downgraded.
func (r *WorkerRunner) maybeRunReviseTriageGate(ctx context.Context, st *runState, qcRes *session.QCResult, frozen bool) (reviseTriageGateResult, error) {
	summaryChanged := !frozen && isReviseQCDecision(qcRes.Verdict.Decision) &&
		st.qcVerdictSummaryChanged(ctx, qcRes.Verdict.Summary)
	st.recordQCVerdictSummary(ctx, qcRes.Verdict.Summary)
	if !isReviseQCDecision(qcRes.Verdict.Decision) ||
		st.qcLedger.HasNewBlockerOrHintUpdateInRound(st.effectiveQCAuditRound()) ||
		summaryChanged {
		return r.runReviseTriageGate(ctx, st, qcRes)
	}
	if st.reviseTriageActiveRound() >= 2 {
		st.emitReviseTriageSkippedResult(ctx, "no new blocker, hint update, or verdict summary change")
	}
	return reviseTriageGateResult{}, nil
}

type reviseTriageGateConfig struct {
	settings  workerspec.ReviseTriageSettings
	provider  provider.Config
	timeout   time.Duration
	startedAt time.Time
}

func (r *WorkerRunner) resolveReviseTriageGateConfig(st *runState) (reviseTriageGateConfig, bool) {
	settings, err := workerspec.EffectiveReviseTriageSettings(st.req.Worker)
	if err != nil {
		st.emitReviseTriageWarning("revise triage skipped: " + err.Error())
		return reviseTriageGateConfig{}, false
	}
	if !settings.Enabled {
		return reviseTriageGateConfig{}, false
	}
	prov, ok := lookupReviseTriageProvider(st.req.ModelProviders, settings.ModelProvider)
	if !ok {
		st.emitReviseTriageWarning("revise triage skipped: model provider not found: " + settings.ModelProvider)
		return reviseTriageGateConfig{}, false
	}
	if r.deps.ReviseTriage == nil {
		st.emitReviseTriageWarning("revise triage skipped: completer is not configured")
		return reviseTriageGateConfig{}, false
	}
	timeout := settings.Timeout
	if timeout <= 0 {
		timeout = defaultReviseTriageTimeout
	}
	return reviseTriageGateConfig{settings: settings, provider: prov, timeout: timeout}, true
}

func (r *WorkerRunner) runReviseTriageGate(ctx context.Context, st *runState, qcRes *session.QCResult) (reviseTriageGateResult, error) {
	if st == nil || qcRes == nil || !isReviseQCDecision(qcRes.Verdict.Decision) {
		if st != nil {
			st.syncPedanticCircuitStateFromLedger()
			if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
				return reviseTriageGateResult{}, resetErr
			}
		}
		return reviseTriageGateResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return reviseTriageGateResult{}, err
	}
	st.syncPedanticCircuitStateFromLedger()
	blockers := st.qcLedger.OpenBlockerIssuesSnapshot()
	if len(blockers) == 0 {
		if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
			return reviseTriageGateResult{}, resetErr
		}
		return reviseTriageGateResult{}, nil
	}
	cfg, ok := r.resolveReviseTriageGateConfig(st)
	if !ok {
		if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
			return reviseTriageGateResult{}, resetErr
		}
		return reviseTriageGateResult{}, nil
	}
	cfg.startedAt = time.Now()
	triageCtx, cancel := context.WithTimeout(ctx, cfg.timeout)
	defer cancel()
	assessment, err := r.completeReviseTriageBatches(triageCtx, st, cfg, qcRes.Verdict.Summary, blockers)
	if err != nil {
		if parentErr := ctx.Err(); parentErr != nil {
			return reviseTriageGateResult{}, parentErr
		}
		if errors.Is(err, errReviseTriageInvalidAssessment) {
			st.emitReviseTriageWarning("revise triage returned an invalid assessment, keeping blockers")
			st.emitReviseTriageResult(ctx, buildReviseTriageResultSummary(
				st.reviseTriageActiveRound(),
				blockers,
				nil,
				nil,
				false,
				reviseTriageDurationMs(cfg.startedAt),
				SecretRedactorFromContext(ctx),
				"invalid assessment; upheld as blocker",
			))
		} else {
			st.emitReviseTriageWarning("revise triage failed, keeping blockers: " + err.Error())
		}
		if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
			return reviseTriageGateResult{}, resetErr
		}
		return reviseTriageGateResult{}, nil
	}
	if parentErr := ctx.Err(); parentErr != nil {
		return reviseTriageGateResult{}, parentErr
	}
	return r.applyReviseTriageAssessment(ctx, st, qcRes, cfg, blockers, assessment)
}

func (r *WorkerRunner) completeReviseTriageBatches(ctx context.Context, st *runState, cfg reviseTriageGateConfig, verdictSummary string, blockers []session.QCIssue) (ReviseTriageAssessment, error) {
	redactor := SecretRedactorFromContext(ctx)
	scrubbed := make([]session.QCIssue, 0, len(blockers))
	for _, blocker := range blockers {
		scrubbed = append(scrubbed, scrubIssueForTriage(blocker, redactor))
	}
	rawWritablePaths := st.req.Worker.WritablePaths
	writablePaths := scrubReviseTriageWritablePaths(redactor, rawWritablePaths)
	roots := reviseTriageScopeRoots(st)
	qcReprosDir := strings.TrimSpace(st.roots.qcReprosDir)
	projected := projectReviseTriageIssuesWithRepros(blockers, scrubbed, rawWritablePaths, roots, qcReprosDir, redactor)
	batches := partitionReviseTriageIssueBatchesProjected(blockers, projected)
	scrubbedByID := make(map[string]session.QCIssue, len(scrubbed))
	for _, issue := range scrubbed {
		scrubbedByID[issue.ID] = issue
	}
	combined := ReviseTriageAssessment{Decisions: make([]ReviseTriageDecision, 0, len(blockers))}
	for _, batch := range batches {
		if err := ctx.Err(); err != nil {
			return ReviseTriageAssessment{}, err
		}
		scrubbedBatch := make([]session.QCIssue, 0, len(batch.issues))
		for _, issue := range batch.issues {
			scrubbedBatch = append(scrubbedBatch, scrubbedByID[issue.ID])
		}
		assessment, err := r.deps.ReviseTriage.Complete(ctx, ReviseTriageRequest{
			Provider:        cfg.provider,
			Model:           cfg.settings.Model,
			ReasoningEffort: cfg.settings.ReasoningEffort,
			MaxOutputTokens: cfg.settings.MaxOutputTokens,
			Timeout:         cfg.timeout,
			LookupEnv:       st.cfg.lookupEnv,
			Input: r.buildReviseTriageInput(ctx, st, cfg, reviseTriageInputBuild{
				gitDiffIssues:  batch.issues,
				scrubbedIssues: scrubbedBatch,
				promptIssues:   batch.projected,
				writablePaths:  writablePaths,
				roots:          roots,
				verdictSummary: verdictSummary,
			}),
		})
		if err != nil {
			return ReviseTriageAssessment{}, err
		}
		if _, valid := validateReviseTriageAssessment(assessment, batch.issues); !valid {
			return ReviseTriageAssessment{}, errReviseTriageInvalidAssessment
		}
		combined.Decisions = append(combined.Decisions, assessment.Decisions...)
	}
	return combined, nil
}

func (r *WorkerRunner) applyReviseTriageAssessment(ctx context.Context, st *runState, qcRes *session.QCResult, cfg reviseTriageGateConfig, blockers []session.QCIssue, assessment ReviseTriageAssessment) (reviseTriageGateResult, error) {
	redactor := SecretRedactorFromContext(ctx)
	round := st.reviseTriageActiveRound()
	durationMs := reviseTriageDurationMs(cfg.startedAt)
	downgrades, valid := validateReviseTriageAssessment(assessment, blockers)
	if !valid {
		st.emitReviseTriageWarning("revise triage returned an invalid assessment, keeping blockers")
		st.emitReviseTriageResult(ctx, buildReviseTriageResultSummary(round, blockers, nil, nil, false, durationMs, redactor, "invalid assessment; upheld as blocker"))
		if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
			return reviseTriageGateResult{}, resetErr
		}
		return reviseTriageGateResult{}, nil
	}
	if len(downgrades) == 0 {
		st.emitReviseTriageResult(ctx, buildReviseTriageResultSummary(round, blockers, assessment.Decisions, map[string]struct{}{}, false, durationMs, redactor, ""))
		if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
			return reviseTriageGateResult{}, resetErr
		}
		return reviseTriageGateResult{}, nil
	}
	downgradedIDs := make([]string, 0, len(downgrades))
	appliedDowngrades := make(map[string]struct{}, len(downgrades))
	for _, decision := range downgrades {
		if downgradeErr := st.qcLedger.DowngradeIssueToNit(decision.IssueID, reviseTriageAuditActor, decision.Rationale); downgradeErr != nil {
			st.emitReviseTriageWarning("revise triage failed to downgrade issue, keeping blocker: " + downgradeErr.Error())
			continue
		}
		downgradedIDs = append(downgradedIDs, decision.IssueID)
		appliedDowngrades[decision.IssueID] = struct{}{}
	}
	remaining := st.qcLedger.OpenBlockerIssuesSnapshot()
	allPedantic := len(remaining) == 0
	st.emitReviseTriageResult(ctx, buildReviseTriageResultSummary(round, blockers, assessment.Decisions, appliedDowngrades, allPedantic, durationMs, redactor, ""))
	if len(downgradedIDs) == 0 {
		if resetErr := r.resetConsecutivePedanticQCRounds(ctx, st); resetErr != nil {
			return reviseTriageGateResult{}, resetErr
		}
		return reviseTriageGateResult{}, nil
	}
	previousConsecutive := st.consecutivePedanticQCRounds
	wasBroken := st.qcCircuitBroken
	if allPedantic {
		st.consecutivePedanticQCRounds++
		if cfg.settings.MaxConsecutivePedanticRounds > 0 &&
			st.consecutivePedanticQCRounds >= cfg.settings.MaxConsecutivePedanticRounds {
			st.qcCircuitBroken = true
		}
	} else {
		st.consecutivePedanticQCRounds = 0
	}
	if st.qcLedger != nil {
		st.qcLedger.SetPedanticCircuitState(st.consecutivePedanticQCRounds, st.qcCircuitBroken)
	}
	if persistErr := r.persistQCLedgerForState(ctx, st); persistErr != nil {
		return reviseTriageGateResult{}, persistErr
	}
	if st.qcCircuitBroken && !wasBroken {
		qcRes.Verdict.Summary = fmt.Sprintf(
			"QC circuit breaker tripped after %d consecutive all-pedantic rounds; skipping further QC rounds",
			st.consecutivePedanticQCRounds,
		)
		if tripErr := r.persistPedanticCircuitCheckpoint(ctx, st, "QC circuit breaker tripped", "skip further QC rounds; run gatekeepers"); tripErr != nil {
			return reviseTriageGateResult{}, tripErr
		}
	} else if st.consecutivePedanticQCRounds != previousConsecutive {
		completed := fmt.Sprintf("QC pedantic round streak updated to %d", st.consecutivePedanticQCRounds)
		if streakErr := r.persistPedanticCircuitCheckpoint(ctx, st, completed, "continue QC enforcement"); streakErr != nil {
			return reviseTriageGateResult{}, streakErr
		}
	}
	st.recordReviseTriageProjection(downgradedIDs)
	if allPedantic {
		qcRes.Verdict.Decision = "pass"
	} else {
		qcRes.OpenIssues = remaining
	}
	st.emitQCVerdictSummary(qcRes.Verdict, st.qcLedger.OpenIssuesSnapshot())
	return reviseTriageGateResult{emitted: true, allPedantic: allPedantic}, nil
}

func (r *WorkerRunner) persistPedanticCircuitCheckpoint(ctx context.Context, st *runState, completed, nextSteps string) error {
	if st == nil || st.saveCheckpoint == nil {
		return nil
	}
	diary := effectiveCheckpointDiary(st.lastDiary, completed, nextSteps)
	if _, err := st.saveCheckpoint(ctx, diary); err != nil {
		return fmt.Errorf("worker runner: persist QC pedantic circuit checkpoint: %w", err)
	}
	return nil
}

func (r *WorkerRunner) resetConsecutivePedanticQCRounds(ctx context.Context, st *runState) error {
	if st == nil || st.consecutivePedanticQCRounds == 0 {
		return nil
	}
	st.consecutivePedanticQCRounds = 0
	if st.qcLedger != nil {
		st.qcLedger.SetPedanticCircuitState(0, st.qcCircuitBroken)
	}
	if err := r.persistQCLedgerForState(ctx, st); err != nil {
		return err
	}
	return r.persistPedanticCircuitCheckpoint(ctx, st, "QC pedantic round streak reset", "continue QC enforcement")
}

func (s *runState) syncPedanticCircuitStateFromLedger() {
	if s == nil || s.qcLedger == nil {
		return
	}
	if s.consecutivePedanticQCRounds != 0 || s.qcCircuitBroken {
		return
	}
	consecutive, broken := s.qcLedger.PedanticCircuitState()
	if consecutive > 0 || broken {
		s.consecutivePedanticQCRounds = consecutive
		s.qcCircuitBroken = broken
	}
}

type reviseTriageInputBuild struct {
	gitDiffIssues  []session.QCIssue
	scrubbedIssues []session.QCIssue
	promptIssues   []reviseTriagePromptIssue
	writablePaths  []string
	roots          session.PathScopeRoots
	verdictSummary string
}

// buildReviseTriageInput renders one triage request from blockers and writable paths that
// have already been scrubbed, so batch budgeting and the rendered projection stay identical.
// Targeted Git diff selection uses the original issues while Issues carries the scrubbed view.
func (r *WorkerRunner) buildReviseTriageInput(ctx context.Context, st *runState, cfg reviseTriageGateConfig, in reviseTriageInputBuild) ReviseTriagePromptInput {
	redactor := SecretRedactorFromContext(ctx)
	effectiveRound := st.effectiveQCAuditRound()
	priorQCRounds := ""
	if effectiveRound >= 2 {
		priorQCRounds = capReviseTriageField(redactor, formatPriorQCRoundsForTriage(st.qcLedger, effectiveRound, redactor), reviseTriagePriorQCRoundsMaxBytes)
	}
	return ReviseTriagePromptInput{
		Round:                 effectiveRound,
		TaskGoal:              st.cfg.initialPrompt,
		QCPrompt:              st.req.QCPrompt,
		QCCriteria:            cloneReviseTriageCriteria(st.qcCriteria),
		GatekeeperSummary:     formatGatekeeperPassSummary(st.gatekeeperResults),
		WorkerSummary:         scrubReviseTriageField(redactor, collectReviseTriageWorkerSummary(st)),
		GitDiffSummary:        scrubReviseTriageField(redactor, r.collectReviseTriageGitDiff(ctx, st, in.gitDiffIssues)),
		PriorHumanDecisions:   scrubReviseTriageField(redactor, collectReviseTriagePriorHumanDecisions(st)),
		PriorQCRounds:         priorQCRounds,
		QCVerdictSummary:      scrubReviseTriageVerdictSummary(redactor, in.verdictSummary),
		OperatorGuidance:      capReviseTriageField(redactor, cfg.settings.Guidance, reviseTriageOperatorGuidanceMaxBytes),
		OperatorBoardMessages: r.collectReviseTriageOperatorBoardMessages(ctx, st, redactor),
		WritablePaths:         in.writablePaths,
		WorkspaceRoot:         in.roots.WorkspaceRoot,
		ArtifactsRoot:         in.roots.ArtifactsRoot,
		QCReprosDir:           strings.TrimSpace(st.roots.qcReprosDir),
		Issues:                in.scrubbedIssues,
		promptIssues:          in.promptIssues,
	}
}

func validateReviseTriageAssessment(assessment ReviseTriageAssessment, blockers []session.QCIssue) ([]ReviseTriageDecision, bool) {
	known := make(map[string]struct{}, len(blockers))
	for _, blocker := range blockers {
		known[blocker.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(assessment.Decisions))
	var downgrades []ReviseTriageDecision
	for _, decision := range assessment.Decisions {
		id := strings.TrimSpace(decision.IssueID)
		if id == "" {
			return nil, false
		}
		if _, ok := known[id]; !ok {
			return nil, false
		}
		if _, dup := seen[id]; dup {
			return nil, false
		}
		seen[id] = struct{}{}
		switch decision.Decision {
		case ReviseTriageDecisionKeepBlocker:
			continue
		case ReviseTriageDecisionDowngradeToNit:
			rationale := strings.TrimSpace(decision.Rationale)
			if rationale == "" {
				return nil, false
			}
			downgrades = append(downgrades, ReviseTriageDecision{IssueID: id, Decision: decision.Decision, Rationale: rationale})
		default:
			return nil, false
		}
	}
	return downgrades, true
}

func lookupReviseTriageProvider(catalog map[string]provider.Config, addr string) (provider.Config, bool) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return provider.Config{}, false
	}
	if cfg, ok := catalog[addr]; ok {
		return cfg.Clone(), true
	}
	if idx := strings.LastIndex(addr, "."); idx >= 0 && idx+1 < len(addr) {
		if cfg, ok := catalog[addr[idx+1:]]; ok {
			return cfg.Clone(), true
		}
	}
	if name := strings.TrimPrefix(addr, "model_provider."); name != addr {
		if cfg, ok := catalog[name]; ok {
			return cfg.Clone(), true
		}
	} else if cfg, ok := catalog["model_provider."+addr]; ok {
		return cfg.Clone(), true
	}
	return provider.Config{}, false
}

func cloneReviseTriageCriteria(criteria map[string]string) map[string]string {
	if len(criteria) == 0 {
		return nil
	}
	out := make(map[string]string, len(criteria))
	for key, value := range criteria {
		out[key] = value
	}
	return out
}

func (s *runState) emitReviseTriageWarning(text string) {
	if s == nil || s.req.OnEvent == nil {
		return
	}
	s.req.OnEvent(harnessruntime.Event{
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              harnessruntime.EventSessionWarning,
		SessionRole:       "qc",
		Round:             s.qcRound,
		SessionID:         s.lastQCSessionID,
		Text:              text,
		ErrorMessage:      text,
	})
}

func (s *runState) reviseTriageActiveRound() int {
	if s == nil {
		return 0
	}
	if round := s.effectiveQCAuditRound(); round > 0 {
		return round
	}
	return s.qcRound
}

func (s *runState) emitReviseTriageSkippedResult(ctx context.Context, reason string) {
	if s == nil {
		return
	}
	s.emitReviseTriageResult(ctx, ReviseTriageResultSummary{
		Round:      s.reviseTriageActiveRound(),
		Decisions:  []ReviseTriageDecisionSummary{},
		Skipped:    true,
		SkipReason: reason,
	})
}

func (s *runState) emitReviseTriageResult(ctx context.Context, result ReviseTriageResultSummary) {
	if s == nil || s.req.OnEvent == nil {
		return
	}
	redactor := SecretRedactorFromContext(ctx)
	if result.Decisions == nil {
		result.Decisions = []ReviseTriageDecisionSummary{}
	}
	for index := range result.Decisions {
		result.Decisions[index].Reason = scrubReviseTriageResultReason(redactor, result.Decisions[index].Reason)
	}
	result.SkipReason = scrubReviseTriageResultReason(redactor, result.SkipReason)
	if result.Round <= 0 {
		result.Round = s.reviseTriageActiveRound()
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return
	}
	s.req.OnEvent(harnessruntime.Event{
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              EventKindReviseTriageResult,
		SessionRole:       reviseTriageAuditActor,
		Round:             result.Round,
		Text:              string(encoded),
	})
}

func reviseTriageDurationMs(startedAt time.Time) int64 {
	if startedAt.IsZero() {
		return 0
	}
	duration := time.Since(startedAt).Milliseconds()
	if duration < 0 {
		return 0
	}
	return duration
}

func scrubReviseTriageResultReason(redactor *redact.Redactor, reason string) string {
	reason = strings.TrimSpace(reason)
	if redactor != nil && reason != "" {
		reason = redactor.ScrubStrict(reason)
	}
	return strings.TrimSpace(truncateUTF8Bytes(reason, reviseTriageResultReasonMaxBytes))
}

func buildReviseTriageResultSummary(round int, blockers []session.QCIssue, decisions []ReviseTriageDecision, applied map[string]struct{}, allPedantic bool, durationMs int64, redactor *redact.Redactor, fallbackReason string) ReviseTriageResultSummary {
	summaries := buildReviseTriageDecisionSummaries(blockers, decisions, applied, redactor, fallbackReason)
	downgraded := 0
	for _, summary := range summaries {
		if summary.Action == reviseTriageActionDowngrade {
			downgraded++
		}
	}
	return ReviseTriageResultSummary{
		Round:           round,
		EvaluatedCount:  len(blockers),
		DowngradedCount: downgraded,
		UpheldCount:     len(blockers) - downgraded,
		AllPedantic:     allPedantic,
		DurationMs:      durationMs,
		Decisions:       summaries,
	}
}

func buildReviseTriageDecisionSummaries(blockers []session.QCIssue, decisions []ReviseTriageDecision, applied map[string]struct{}, redactor *redact.Redactor, fallbackReason string) []ReviseTriageDecisionSummary {
	byID := make(map[string]ReviseTriageDecision, len(decisions))
	for _, decision := range decisions {
		byID[strings.TrimSpace(decision.IssueID)] = decision
	}
	out := make([]ReviseTriageDecisionSummary, 0, len(blockers))
	for _, blocker := range blockers {
		entry := ReviseTriageDecisionSummary{
			IssueID: blocker.ID,
			Action:  reviseTriageActionKeep,
			Reason:  fallbackReason,
		}
		decision, ok := byID[blocker.ID]
		if !ok && fallbackReason == "" {
			entry.Reason = "upheld as blocker"
		}
		if ok {
			switch decision.Decision {
			case ReviseTriageDecisionDowngradeToNit:
				if _, downgraded := applied[blocker.ID]; downgraded {
					entry.Action = reviseTriageActionDowngrade
					entry.Reason = decision.Rationale
				} else if fallbackReason == "" {
					entry.Reason = "downgrade not applied; upheld as blocker"
				}
			case ReviseTriageDecisionKeepBlocker:
				entry.Reason = decision.Rationale
			}
		}
		entry.Reason = scrubReviseTriageResultReason(redactor, entry.Reason)
		if entry.Reason == "" {
			if entry.Action == reviseTriageActionDowngrade {
				entry.Reason = "downgraded to nit"
			} else {
				entry.Reason = "upheld as blocker"
			}
		}
		out = append(out, entry)
	}
	return out
}

const reviseTriageGitStatMaxBytes = 8 << 10

func scrubReviseTriageField(redactor *redact.Redactor, value string) string {
	if redactor == nil || strings.TrimSpace(value) == "" {
		return value
	}
	return redactor.Scrub(value)
}

func capReviseTriageField(redactor *redact.Redactor, value string, maxBytes int) string {
	scrubbed := scrubReviseTriageField(redactor, value)
	if strings.TrimSpace(scrubbed) == "" {
		return ""
	}
	return truncateUTF8Bytes(scrubbed, maxBytes)
}

func scrubReviseTriageVerdictSummary(redactor *redact.Redactor, summary string) string {
	if redactor != nil && strings.TrimSpace(summary) != "" {
		summary = redactor.ScrubStrict(summary)
	}
	if strings.TrimSpace(summary) == "" {
		return ""
	}
	return truncateUTF8Bytes(summary, reviseTriageQCVerdictSummaryMaxBytes)
}

func collectReviseTriageWorkerSummary(st *runState) string {
	if st == nil {
		return ""
	}
	summary := strings.TrimSpace(st.lastWorkSummary)
	artifactSummary := readReviseTriageSummaryFile(st.roots.artifactsDir)
	switch {
	case summary == "":
		return artifactSummary
	case artifactSummary == "" || strings.Contains(summary, artifactSummary):
		return summary
	default:
		return summary + "\n\nsummary.md:\n" + artifactSummary
	}
}

func readReviseTriageSummaryFile(artifactsDir string) string {
	dir := strings.TrimSpace(artifactsDir)
	if dir == "" {
		return ""
	}
	file, err := os.Open(filepath.Join(dir, "summary.md")) //nolint:gosec // G304: dir is the internal run artifacts directory
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, int64(reviseTriageWorkerSummaryMaxBytes)))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(raw), "\uFFFD"))
}

func collectReviseTriagePriorHumanDecisions(st *runState) string {
	if st == nil {
		return ""
	}
	var sections []string
	if board := formatBoardDecisionContext(st.boardConversation); board != "" {
		sections = append(sections, board)
	}
	return strings.Join(sections, "\n\n")
}

func (r *WorkerRunner) collectReviseTriageGitDiff(ctx context.Context, st *runState, issues []session.QCIssue) string {
	if r == nil || st == nil {
		return ""
	}
	workspaceDir := strings.TrimSpace(st.roots.workspaceDir)
	baseSHA := strings.TrimSpace(st.baseSHA)
	if workspaceDir == "" || !git.IsValidCommitSHA(baseSHA) || r.deps.GitAdapter == nil {
		return ""
	}
	headSHA, err := r.deps.GitAdapter.HeadSHA(ctx, workspaceDir)
	if err != nil {
		return ""
	}
	headSHA = strings.TrimSpace(headSHA)
	if !git.IsValidCommitSHA(headSHA) || headSHA == baseSHA {
		return ""
	}
	var sections []string
	budget := reviseTriageGitDiffSummaryMaxBytes
	if stat := runReviseTriageGitDiff(ctx, workspaceDir, []string{"--stat"}, baseSHA, headSHA, nil, minInt(reviseTriageGitStatMaxBytes, budget)); stat != "" {
		section := "git diff --stat:\n" + stat
		sections = append(sections, section)
		budget -= len(section) + 2
	}
	if paths := reviseTriageIssuePaths(issues); len(paths) > 0 && budget > 0 {
		if hunks := runReviseTriageGitDiff(ctx, workspaceDir, []string{"-U3"}, baseSHA, headSHA, paths, budget); hunks != "" {
			sections = append(sections, "Targeted diff hunks:\n"+hunks)
		}
	}
	return truncateUTF8Bytes(strings.Join(sections, "\n\n"), reviseTriageGitDiffSummaryMaxBytes)
}

func reviseTriageIssuePaths(issues []session.QCIssue) []string {
	seen := make(map[string]struct{}, len(issues))
	paths := make([]string, 0, len(issues))
	for _, issue := range issues {
		path := strings.TrimSpace(issue.CanonicalPath)
		if path == session.QCCanonicalArtifactsTarget || strings.HasPrefix(path, session.QCCanonicalArtifactsTarget+"/") {
			continue
		}
		if path == "" {
			path = strings.TrimSpace(issue.Path)
		}
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func runReviseTriageGitDiff(ctx context.Context, workspaceDir string, flags []string, baseSHA, headSHA string, paths []string, limit int) string {
	if limit <= 0 {
		return ""
	}
	args := []string{"-C", workspaceDir, "-c", "core.quotepath=false", "diff", "--no-color", "--no-ext-diff"}
	args = append(args, flags...)
	args = append(args, baseSHA, headSHA, "--")
	args = append(args, paths...)
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: vetted git diff subprocess with internal arguments
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ""
	}
	if err := cmd.Start(); err != nil {
		return ""
	}
	raw, readErr := io.ReadAll(io.LimitReader(stdout, int64(limit+1)))
	if len(raw) > limit || readErr != nil {
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if readErr != nil || (waitErr != nil && len(raw) <= limit) {
		return ""
	}
	if len(raw) > limit {
		raw = raw[:limit]
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(raw), "\uFFFD"))
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
