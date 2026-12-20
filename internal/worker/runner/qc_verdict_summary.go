package runner

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// QCVerdictSummaryKind is the node log event kind carrying one QC round's verdict summary.
const QCVerdictSummaryKind = "qc_verdict_summary"

// EventKindQCVerdictSummary is a runner-local sentinel kind mapped onto QCVerdictSummaryKind.
const EventKindQCVerdictSummary = harnessruntime.EventKind(-1)

// QCRoundVerdictIssueSummary is the trimmed open-issue projection carried in a verdict summary.
type QCRoundVerdictIssueSummary struct {
	ID        string `json:"id"`
	Criterion string `json:"criterion"`
	Code      string `json:"code"`
	Severity  string `json:"severity"`
	Message   string `json:"message"`
	Path      string `json:"path"`
}

// QCRoundVerdictSummary is the compact per-round QC verdict summary emitted to the node log.
type QCRoundVerdictSummary struct {
	// VerdictID is a stable producer-assigned identity for this emitted verdict. It survives
	// redelivery through task-event logs and lets consumers distinguish independent verdicts
	// that happen to share run, node, epoch, round, content, or timestamps.
	VerdictID    string                       `json:"verdict_id,omitempty"`
	Round        int                          `json:"round"`
	Decision     string                       `json:"decision"`
	Summary      string                       `json:"summary"`
	BlockerCount int                          `json:"blocker_count"`
	NitCount     int                          `json:"nit_count"`
	Issues       []QCRoundVerdictIssueSummary `json:"issues"`
	Timestamp    time.Time                    `json:"timestamp"`
	// OriginalDecision records the QC decision before revise-triage downgrades.
	OriginalDecision string `json:"original_decision,omitempty"`
	// TriagedDowngrades counts blockers downgraded to nit by revise-triage this round.
	TriagedDowngrades int `json:"triaged_downgrades,omitempty"`
	// TriageDowngradedIDs lists the issue IDs downgraded to nit by revise-triage.
	TriageDowngradedIDs []string `json:"triage_downgraded_ids,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// QCCircuitBroken surfaces that consecutive all-pedantic triage tripped the QC circuit breaker.
	QCCircuitBroken bool `json:"qc_circuit_broken,omitempty"`
	// ConsecutivePedanticRounds counts consecutive all-pedantic triage rounds.
	ConsecutivePedanticRounds int `json:"consecutive_pedantic_rounds,omitempty"`
}

// BuildQCRoundVerdictSummary projects a QC verdict and its open issues into the compact summary.
func BuildQCRoundVerdictSummary(round int, verdict session.QCVerdict, openIssues []session.QCIssue) QCRoundVerdictSummary {
	out := QCRoundVerdictSummary{
		Round:    round,
		Decision: strings.ToLower(strings.TrimSpace(verdict.Decision)),
		Summary:  strings.TrimSpace(verdict.Summary),
		Issues:   make([]QCRoundVerdictIssueSummary, 0, len(openIssues)),
	}
	for _, issue := range openIssues {
		if issue.Resolved {
			continue
		}
		severity := normalizeQCIssueSeverity(issue.Severity)
		if severity == session.QCSeverityBlocker {
			out.BlockerCount++
		} else {
			out.NitCount++
		}
		out.Issues = append(out.Issues, QCRoundVerdictIssueSummary{
			ID:        issue.ID,
			Criterion: issue.Criterion,
			Code:      issue.Code,
			Severity:  severity,
			Message:   issue.Message,
			Path:      issue.Path,
		})
	}
	return out
}

// ParseQCRoundVerdictSummary decodes a qc_verdict_summary log text payload.
func ParseQCRoundVerdictSummary(text string) (QCRoundVerdictSummary, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return QCRoundVerdictSummary{}, false
	}
	var out QCRoundVerdictSummary
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return QCRoundVerdictSummary{}, false
	}
	if strings.TrimSpace(out.Decision) == "" {
		return QCRoundVerdictSummary{}, false
	}
	return out, true
}

func normalizeQCIssueSeverity(raw string) string {
	severity := strings.ToLower(strings.TrimSpace(raw))
	if severity == "" {
		return session.QCSeverityBlocker
	}
	return severity
}

func (s *runState) resetQCVerdictTriageProjection() {
	if s == nil {
		return
	}
	s.qcVerdictOriginalDecision = ""
	s.qcVerdictTriagedDowngrades = 0
	s.qcVerdictTriageDowngradedIDs = nil
}

func (s *runState) recordReviseTriageProjection(downgradedIDs []string) {
	if s == nil || len(downgradedIDs) == 0 {
		return
	}
	s.qcVerdictOriginalDecision = "revise"
	s.qcVerdictTriagedDowngrades = len(downgradedIDs)
	s.qcVerdictTriageDowngradedIDs = slices.Clone(downgradedIDs)
}

func (s *runState) emitQCVerdictSummary(verdict session.QCVerdict, openIssues []session.QCIssue) {
	if s == nil || s.req.OnEvent == nil {
		return
	}
	now := time.Now().UTC()
	verdictID := uuid.NewString()
	summary := BuildQCRoundVerdictSummary(s.qcRound, verdict, openIssues)
	summary.VerdictID = verdictID
	summary.Timestamp = now
	summary.OriginalDecision = s.qcVerdictOriginalDecision
	summary.TriagedDowngrades = s.qcVerdictTriagedDowngrades
	summary.TriageDowngradedIDs = slices.Clone(s.qcVerdictTriageDowngradedIDs)
	summary.QCCircuitBroken = s.qcCircuitBroken
	summary.ConsecutivePedanticRounds = s.consecutivePedanticQCRounds
	encoded, err := json.Marshal(summary)
	if err != nil {
		return
	}
	s.req.OnEvent(harnessruntime.Event{
		EventID:           verdictID,
		TimestampUnixNano: now.UnixNano(),
		Kind:              EventKindQCVerdictSummary,
		SessionRole:       "qc",
		Round:             s.qcRound,
		SessionID:         s.lastQCSessionID,
		Model:             s.lastQCBase.Model,
		Text:              string(encoded),
	})
}
