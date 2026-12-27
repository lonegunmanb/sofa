package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	internalsession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/session"
)

// OutcomeStatus classifies the terminal or paused outcome of a node execution.
type OutcomeStatus string

const (
	// StatusSucceeded reports that the node produced a publishable result.
	StatusSucceeded OutcomeStatus = "succeeded"
	// StatusWaitingHuman reports that the node paused on a decision card.
	StatusWaitingHuman OutcomeStatus = "waiting_human"
	// StatusPaused reports that the node yielded to a cooperative pause request.
	StatusPaused OutcomeStatus = "paused"
	// StatusFallbackTriggered reports that the node fell back to a declared fallback worker.
	StatusFallbackTriggered OutcomeStatus = "fallback_triggered"
	// StatusFailed reports that the node execution failed terminal.
	StatusFailed OutcomeStatus = "failed"
)

// NodeOutcome captures the full structured result of executing a single worker node. It is the
// frozen result contract of [NodeExecutor]: every field either lives in this package, in another
// nib package, or is an opaque JSON payload.
type NodeOutcome struct {
	Status            OutcomeStatus                `json:"status"`
	WorkBranch        string                       `json:"work_branch,omitempty"`
	CommitSHA         string                       `json:"commit_sha,omitempty"`
	ResultJSON        json.RawMessage              `json:"result_json,omitempty"`
	Artifacts         []artifact.PublishedArtifact `json:"artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	FallbackName      string                       `json:"fallback_name,omitempty"`
	FallbackTarget    string                       `json:"fallback_target,omitempty"`
	FallbackReason    string                       `json:"fallback_reason,omitempty"`
	FallbackArtifacts []artifact.PublishedArtifact `json:"fallback_artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	DecisionRequest   *session.DecisionRequest     `json:"decision_request,omitempty"`
	PauseReason       string                       `json:"pause_reason,omitempty"`
	FailureReason     string                       `json:"failure_reason,omitempty"`
	// ArbitrationDecision carries the durable duo_review evidence when the node pauses for a human
	// override confirmation or a split verdict. It is nil for every non-arbitrated outcome.
	ArbitrationDecision *ArbitrationDecisionPayload `json:"arbitration_decision,omitempty"`
}

// ArbitrationDecisionPayload is the frozen DTO the control plane persists on a decision card. It
// carries both expert opinions plus the exact e2 ResultJSON so a later epoch can publish the
// approved work without rerunning the terminated session.
type ArbitrationDecisionPayload struct {
	TriggerRound      int                                `json:"trigger_round"`
	RouteReason       string                             `json:"route_reason,omitempty"`
	SplitReason       string                             `json:"split_reason,omitempty"`
	IsOverrideConfirm bool                               `json:"is_override_confirm,omitempty"`
	IsBudgetExhausted bool                               `json:"is_budget_exhausted,omitempty"`
	ArbitrationsUsed  int                                `json:"arbitrations_used,omitempty"`
	MaxArbitrations   int                                `json:"max_arbitrations,omitempty"`
	FailedCriteria    []string                           `json:"failed_criteria,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	QCSummary         string                             `json:"qc_summary,omitempty"`
	Expert1           *internalsession.ArbitratorOpinion `json:"expert1,omitempty"`
	Expert2           *internalsession.ArbitratorOpinion `json:"expert2,omitempty"`
	ResultJSON        json.RawMessage                    `json:"result_json,omitempty"`
	// CheckpointSeq/FinalSHA/HasArtifacts/ArtifactsSHA256 bind an approve_e2 ruling to the exact
	// arbitration pause checkpoint. They are immutable evidence, never re-derived on resume.
	CheckpointSeq   uint64 `json:"checkpoint_seq,omitempty"`
	FinalSHA        string `json:"final_sha,omitempty"`
	HasArtifacts    bool   `json:"has_artifacts,omitempty"`
	ArtifactsSHA256 string `json:"artifacts_sha256,omitempty"`
}

// ArbitrationDirectiveAction is the human ruling a duo_review arbitration card produced.
type ArbitrationDirectiveAction string

const (
	// ArbitrationDirectiveApproveE2 publishes the persisted e2 terminal result unchanged.
	ArbitrationDirectiveApproveE2 ArbitrationDirectiveAction = "approve_e2"
	// ArbitrationDirectiveAdoptExpert1 adopts expert1's remediation plan and reruns.
	ArbitrationDirectiveAdoptExpert1 ArbitrationDirectiveAction = "adopt_expert1"
	// ArbitrationDirectiveAdoptExpert2 adopts expert2's remediation plan and reruns.
	ArbitrationDirectiveAdoptExpert2 ArbitrationDirectiveAction = "adopt_expert2"
	// ArbitrationDirectiveClarifyAndRework reworks with the human clarification.
	ArbitrationDirectiveClarifyAndRework ArbitrationDirectiveAction = "clarify_and_rework"
	// ArbitrationDirectiveFail fails the node deterministically after an exhausted arbitration budget.
	ArbitrationDirectiveFail ArbitrationDirectiveAction = "fail"
)

// ArbitrationResumeDirective is the durable human ruling the control plane forwards to the next
// epoch of the paused node. It is written by the decision surface and consumed by the executor.
type ArbitrationResumeDirective struct {
	Action             ArbitrationDirectiveAction `json:"action"`
	SelectedExpertRole string                     `json:"selected_expert_role,omitempty"` // "expert1" | "expert2"
	SelectedPlan       string                     `json:"selected_plan,omitempty"`        // RemediationPlan snapshot of the adopted expert
	HumanFeedback      string                     `json:"human_feedback,omitempty"`       // trimmed SubmitDecision.AnswerText
	TriggerRound       int                        `json:"trigger_round"`
	ResultJSON         json.RawMessage            `json:"result_json,omitempty"` // persisted e2 terminal tool output for approve_e2
	// The exact arbitration pause checkpoint fingerprint. approve_e2 must restore only this record
	// and must never fall back to an older checkpoint.
	CheckpointSeq   uint64 `json:"checkpoint_seq,omitempty"`
	FinalSHA        string `json:"final_sha,omitempty"`
	HasArtifacts    bool   `json:"has_artifacts,omitempty"`
	ArtifactsSHA256 string `json:"artifacts_sha256,omitempty"`
}

// commitSHAPattern matches the full lowercase 40-hex (SHA-1) or 64-hex (SHA-256) commit id the Git boundary emits.
var commitSHAPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ValidCommitSHA reports whether sha is a full lowercase 40-hex (SHA-1) or 64-hex (SHA-256) commit id.
func ValidCommitSHA(sha string) bool {
	return commitSHAPattern.MatchString(sha)
}

// Plan returns the human-approved plan text carried by the directive: the clarification for a
// clarify_and_rework ruling, otherwise the selected plan.
func (d *ArbitrationResumeDirective) Plan() string {
	if d == nil {
		return ""
	}
	switch d.Action {
	case ArbitrationDirectiveClarifyAndRework:
		return strings.TrimSpace(d.HumanFeedback)
	default:
		return strings.TrimSpace(d.SelectedPlan)
	}
}

// ValidateApproveE2Fingerprint rejects a directive that cannot bind approve_e2 to an exact
// checkpoint. A legacy card without the fingerprint, or a malformed one, must fail instead of
// silently backfilling from the latest checkpoint.
func (d *ArbitrationResumeDirective) ValidateApproveE2Fingerprint() error {
	if d == nil || d.Action != ArbitrationDirectiveApproveE2 {
		return nil
	}
	if d.CheckpointSeq == 0 {
		return errors.New("worker runner: approve_e2 fingerprint is missing checkpoint_seq")
	}
	if !ValidCommitSHA(d.FinalSHA) {
		return fmt.Errorf("worker runner: approve_e2 fingerprint has invalid final_sha %q", d.FinalSHA)
	}
	if !d.HasArtifacts && d.ArtifactsSHA256 != "" {
		return fmt.Errorf("worker runner: approve_e2 fingerprint has artifacts_sha256 %q but has_artifacts is false", d.ArtifactsSHA256)
	}
	if d.HasArtifacts && !blob.IsValidSHA256Hex(d.ArtifactsSHA256) {
		return fmt.Errorf("worker runner: approve_e2 fingerprint has malformed artifacts_sha256 %q", d.ArtifactsSHA256)
	}
	return nil
}
