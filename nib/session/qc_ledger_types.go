package session

const (
	QCSeverityBlocker    = "blocker"
	QCSeverityNit        = "nit"
	QCSeveritySuggestion = "suggestion"
)

// QCSupersededByArbitrationReason is the resolution evidence recorded when arbitration archives
// every open issue before a stateless fresh QC starts.
const QCSupersededByArbitrationReason = "superseded_by_arbitration"

// QCIssueInput describes a single issue opened by the QC agent without a model-chosen ID.
type QCIssueInput struct {
	Criterion        string `json:"criterion"`
	Code             string `json:"code"`
	Message          string `json:"message"`
	Path             string `json:"path,omitempty"`
	Evidence         string `json:"evidence,omitempty"`
	RepairHint       string `json:"repair_hint,omitempty"`
	Severity         string `json:"severity,omitempty"`
	RealisticTrigger string `json:"realistic_trigger,omitempty"`
	ReproSnippet     string `json:"repro_snippet,omitempty"`
	ReproFile        string `json:"repro_file,omitempty"`
	// CanonicalPath is host-computed from the reported path and QC-visible roots; it is never
	// accepted from model tool arguments.
	CanonicalPath string `json:"-"`
}

// QCNegotiationEntry records one Worker/QC exchange on a specific issue.
type QCNegotiationEntry struct {
	Round     int    `json:"round"`
	Actor     string `json:"actor"`
	Action    string `json:"action"`
	Rationale string `json:"rationale"`
}

// QCIssue represents a host-tracked QC issue with a deterministic monotonic ID (QC-001, ...).
type QCIssue struct {
	ID                 string               `json:"id"`
	Criterion          string               `json:"criterion"`
	Code               string               `json:"code"`
	Message            string               `json:"message"`
	Path               string               `json:"path,omitempty"`
	CanonicalPath      string               `json:"canonical_path,omitempty"`
	Evidence           string               `json:"evidence,omitempty"`
	RepairHint         string               `json:"repair_hint,omitempty"`
	Resolved           bool                 `json:"resolved"`
	ResolvedRound      int                  `json:"resolved_round,omitempty"`
	ResolutionEvidence string               `json:"resolution_evidence,omitempty"`
	Severity           string               `json:"severity"`
	RealisticTrigger   string               `json:"realistic_trigger,omitempty"`
	ReproSnippet       string               `json:"repro_snippet,omitempty"`
	ReproFile          string               `json:"repro_file,omitempty"`
	OpenedRound        int                  `json:"opened_round,omitempty"`
	HintUpdateCount    int                  `json:"hint_update_count,omitempty"`
	NegotiationHistory []QCNegotiationEntry `json:"negotiation_history,omitempty"`
}

// QCVerdict records the validated outcome of sofa_qc_submit_verdict.
type QCVerdict struct {
	Decision string `json:"decision"`
	Summary  string `json:"summary"`
}
