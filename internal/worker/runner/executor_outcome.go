package runner

import (
	"encoding/json"

	"github.com/lonegunmanb/sofa/nib/artifact"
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
}
