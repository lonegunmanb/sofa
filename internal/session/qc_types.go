package session

import nibsession "github.com/lonegunmanb/sofa/nib/session"

const (
	QCSeverityBlocker    = "blocker"
	QCSeverityNit        = "nit"
	QCSeveritySuggestion = "suggestion"
)

// QCSupersededByArbitrationReason is the resolution evidence recorded when arbitration archives
// every open issue before a stateless fresh QC starts.
const QCSupersededByArbitrationReason = "superseded_by_arbitration"

// QCCanonicalArtifactsTarget is the root-independent canonical repair target for artifact issues.
const QCCanonicalArtifactsTarget = nibsession.QCCanonicalArtifactsTarget

// QCIssueInput describes a single issue opened by the QC agent without a model-chosen ID.
type QCIssueInput struct {
	Criterion        string `json:"criterion"`
	Code             string `json:"code"`
	Message          string `json:"message"`
	Path             string `json:"path,omitempty"`
	AnchorLine       int    `json:"anchor_line,omitempty"`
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
	ID                   string               `json:"id"`
	Criterion            string               `json:"criterion"`
	Code                 string               `json:"code"`
	Message              string               `json:"message"`
	Path                 string               `json:"path,omitempty"`
	AnchorLine           int                  `json:"anchor_line,omitempty"`
	CanonicalPath        string               `json:"canonical_path,omitempty"`
	Evidence             string               `json:"evidence,omitempty"`
	RepairHint           string               `json:"repair_hint,omitempty"`
	Resolved             bool                 `json:"resolved"`
	ResolvedRound        int                  `json:"resolved_round,omitempty"`
	ResolutionEvidence   string               `json:"resolution_evidence,omitempty"`
	Severity             string               `json:"severity"`
	AutoDowngradedReason string               `json:"auto_downgraded_reason,omitempty"`
	RealisticTrigger     string               `json:"realistic_trigger,omitempty"`
	ReproSnippet         string               `json:"repro_snippet,omitempty"`
	ReproFile            string               `json:"repro_file,omitempty"`
	OpenedRound          int                  `json:"opened_round,omitempty"`
	HintUpdateCount      int                  `json:"hint_update_count,omitempty"`
	NegotiationHistory   []QCNegotiationEntry `json:"negotiation_history,omitempty"`
}

// QCVerdict records the validated outcome of sofa_qc_submit_verdict.
type QCVerdict struct {
	Decision string `json:"decision"`
	Summary  string `json:"summary"`
}

// QCLedgerStore is the domain ledger interface consumed by QC protocol tools and session runners.
// *QCLedger implements it; unit tests may inject lightweight fakes.
type QCLedgerStore interface {
	Criteria() map[string]string
	SetCurrentRound(round int)
	OpenIssues(inputs []QCIssueInput) ([]QCIssue, error)
	UpdateIssueHint(id, repairHint string) (QCIssue, error)
	ResolveIssues(ids []string, resolutionEvidence string) ([]QCIssue, error)
	SubmitVerdict(decision, summary string) (QCVerdict, error)
	OpenIssuesSnapshot() []QCIssue
	OpenBlockerIssuesSnapshot() []QCIssue
	AllIssues() []QCIssue
	DowngradeIssue(id, rationale string) (QCIssue, error)
	AppendNegotiation(id string, entry QCNegotiationEntry) error
	Snapshot() ([]byte, error)
	Restore(data []byte) error
}

// QCLedgerReproFileUpdater is an optional QCLedgerStore capability that updates an open blocker's
// repair_hint and (when non-empty) attaches a validated repro_file path atomically.
type QCLedgerReproFileUpdater interface {
	UpdateIssueHintWithReproFile(id, repairHint, reproFile string) (QCIssue, error)
}
