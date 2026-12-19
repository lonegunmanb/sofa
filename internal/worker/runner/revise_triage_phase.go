package runner

import (
	"context"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	reviseTriageAuditActor     = "revise_triage"
	defaultReviseTriageTimeout = 60 * time.Second
)

type reviseTriageGateResult struct {
	emitted bool
}

func isReviseQCDecision(decision string) bool {
	return strings.EqualFold(strings.TrimSpace(decision), "revise")
}

type reviseTriageGateConfig struct {
	settings workerspec.ReviseTriageSettings
	provider provider.Config
	timeout  time.Duration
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
		return reviseTriageGateResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return reviseTriageGateResult{}, err
	}
	blockers := st.qcLedger.OpenBlockerIssuesSnapshot()
	if len(blockers) == 0 {
		return reviseTriageGateResult{}, nil
	}
	cfg, ok := r.resolveReviseTriageGateConfig(st)
	if !ok {
		return reviseTriageGateResult{}, nil
	}
	triageCtx, cancel := context.WithTimeout(ctx, cfg.timeout)
	defer cancel()
	assessment, err := r.deps.ReviseTriage.Complete(triageCtx, ReviseTriageRequest{
		Provider:        cfg.provider,
		Model:           cfg.settings.Model,
		ReasoningEffort: cfg.settings.ReasoningEffort,
		MaxOutputTokens: cfg.settings.MaxOutputTokens,
		Timeout:         cfg.timeout,
		LookupEnv:       st.cfg.lookupEnv,
		Input: ReviseTriagePromptInput{
			TaskGoal:          st.cfg.initialPrompt,
			QCPrompt:          st.req.QCPrompt,
			QCCriteria:        cloneReviseTriageCriteria(st.qcCriteria),
			GatekeeperSummary: formatGatekeeperPassSummary(st.gatekeeperResults),
			Issues:            blockers,
		},
	})
	if err != nil {
		if parentErr := ctx.Err(); parentErr != nil {
			return reviseTriageGateResult{}, parentErr
		}
		st.emitReviseTriageWarning("revise triage failed, keeping blockers: " + err.Error())
		return reviseTriageGateResult{}, nil
	}
	if parentErr := ctx.Err(); parentErr != nil {
		return reviseTriageGateResult{}, parentErr
	}
	downgrades, valid := validateReviseTriageAssessment(assessment, blockers)
	if !valid {
		st.emitReviseTriageWarning("revise triage returned an invalid assessment, keeping blockers")
		return reviseTriageGateResult{}, nil
	}
	if len(downgrades) == 0 {
		return reviseTriageGateResult{}, nil
	}
	downgradedIDs := make([]string, 0, len(downgrades))
	for _, decision := range downgrades {
		if downgradeErr := st.qcLedger.DowngradeIssueToNit(decision.IssueID, reviseTriageAuditActor, decision.Rationale); downgradeErr != nil {
			st.emitReviseTriageWarning("revise triage failed to downgrade issue, keeping blocker: " + downgradeErr.Error())
			continue
		}
		downgradedIDs = append(downgradedIDs, decision.IssueID)
	}
	if len(downgradedIDs) == 0 {
		return reviseTriageGateResult{}, nil
	}
	if persistErr := r.persistQCLedger(ctx, st.req.Epoch, st.qcLedger); persistErr != nil {
		return reviseTriageGateResult{}, persistErr
	}
	st.recordReviseTriageProjection(downgradedIDs)
	remaining := st.qcLedger.OpenBlockerIssuesSnapshot()
	if len(remaining) == 0 {
		qcRes.Verdict.Decision = "pass"
	} else {
		qcRes.OpenIssues = remaining
	}
	st.emitQCVerdictSummary(qcRes.Verdict, st.qcLedger.OpenIssuesSnapshot())
	return reviseTriageGateResult{emitted: true}, nil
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
