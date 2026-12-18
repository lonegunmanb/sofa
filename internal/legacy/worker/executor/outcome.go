package executor

import "github.com/lonegunmanb/sofa/internal/worker/runner"

// OutcomeStatus is a deprecated alias for runner.OutcomeStatus.
type OutcomeStatus = runner.OutcomeStatus

const (
	StatusSucceeded         = runner.StatusSucceeded
	StatusWaitingHuman      = runner.StatusWaitingHuman
	StatusPaused            = runner.StatusPaused
	StatusFallbackTriggered = runner.StatusFallbackTriggered
	StatusFailed            = runner.StatusFailed
)

// NodeOutcome is a deprecated alias for runner.NodeOutcome.
type NodeOutcome = runner.NodeOutcome

// ArbitrationDecisionPayload is a deprecated alias for runner.ArbitrationDecisionPayload.
type ArbitrationDecisionPayload = runner.ArbitrationDecisionPayload

// ArbitrationDirectiveAction is a deprecated alias for runner.ArbitrationDirectiveAction.
type ArbitrationDirectiveAction = runner.ArbitrationDirectiveAction

const (
	ArbitrationDirectiveApproveE2        = runner.ArbitrationDirectiveApproveE2
	ArbitrationDirectiveAdoptExpert1     = runner.ArbitrationDirectiveAdoptExpert1
	ArbitrationDirectiveAdoptExpert2     = runner.ArbitrationDirectiveAdoptExpert2
	ArbitrationDirectiveClarifyAndRework = runner.ArbitrationDirectiveClarifyAndRework
	ArbitrationDirectiveFail             = runner.ArbitrationDirectiveFail
)

// ArbitrationResumeDirective is a deprecated alias for runner.ArbitrationResumeDirective.
type ArbitrationResumeDirective = runner.ArbitrationResumeDirective

// ValidCommitSHA reports whether sha is a full lowercase 40-character Git commit SHA.
var ValidCommitSHA = runner.ValidCommitSHA
