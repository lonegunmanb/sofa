package session

// ArbitratorEvidence pins an expert claim to a concrete file:line.
type ArbitratorEvidence struct {
	File  string `json:"file"`
	Line  int    `json:"line"`
	Quote string `json:"quote,omitempty"`
}

// ArbitratorOpinion is the structured, read-only conclusion submitted by one expert.
type ArbitratorOpinion struct {
	ExpertRole      string               `json:"expert_role"`
	Verdict         string               `json:"verdict"`
	FailedCriteria  []string             `json:"failed_criteria,omitempty"`
	Evidence        []ArbitratorEvidence `json:"evidence,omitempty"`
	RootCause       string               `json:"root_cause,omitempty"`
	RemediationPlan string               `json:"remediation_plan,omitempty"`
	Summary         string               `json:"summary"`
}

const (
	// ArbitratorVerdictOverruleQC is the wire verdict that overrules the prior review verdict.
	ArbitratorVerdictOverruleQC = "overrule_qc"
	// ArbitratorVerdictUpholdQC is the wire verdict that upholds the prior review verdict.
	ArbitratorVerdictUpholdQC = "uphold_qc"
)
