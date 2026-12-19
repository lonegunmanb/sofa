package runner

import (
	"context"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// MergeStatus classifies the outcome of ExecuteMergeCandidate.
type MergeStatus string

const (
	// MergeStatusSucceeded reports an integrated candidate.
	MergeStatusSucceeded MergeStatus = "succeeded"
	// MergeStatusReworkSource reports a candidate that must be reworked against its source.
	MergeStatusReworkSource MergeStatus = "rework_source"
)

// MergeCandidateResult captures the deterministic result of ExecuteMergeCandidate.
type MergeCandidateResult struct {
	Status            MergeStatus
	TargetBranch      string
	LatestTargetSHA   string
	MergedCommitSHA   string
	ConflictFiles     []string
	GatekeeperFailure *sandboxruntime.GatekeeperFailure
	FailureReport     string
}

// MergeExecutor runs one merge candidate. It is an optional domain extension: a host that does
// not register one leaves the merge route disabled.
type MergeExecutor interface {
	ExecuteMergeCandidate(ctx context.Context, req MergeCandidateRequest) (MergeCandidateResult, error)
}
