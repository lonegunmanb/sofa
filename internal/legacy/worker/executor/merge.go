package executor

import "github.com/lonegunmanb/sofa/internal/worker/runner"

// MergeStatus is a deprecated alias for runner.MergeStatus.
type MergeStatus = runner.MergeStatus

const (
	MergeStatusSucceeded    = runner.MergeStatusSucceeded
	MergeStatusReworkSource = runner.MergeStatusReworkSource
)

// MergeCandidateRequest is a deprecated alias for runner.MergeCandidateRequest.
type MergeCandidateRequest = runner.MergeCandidateRequest

// MergeCandidateResult is a deprecated alias for runner.MergeCandidateResult.
type MergeCandidateResult = runner.MergeCandidateResult

// MergeExecutor is a deprecated alias for runner.MergeExecutor.
type MergeExecutor = runner.MergeExecutor
